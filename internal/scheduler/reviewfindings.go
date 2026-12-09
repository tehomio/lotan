// Count-only review findings: the per-tick sampling of a Build run's
// build-dispositions.json into run.review_findings, and the run-end capture
// of a Research run's review-dispositions.md into
// review-findings.research.json. Both parsers keep severities or
// classifications and round numbers only: no finding id, lane, text,
// evidence or summary ever leaves them, so nothing journaled or written here
// can carry one.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
)

const (
	// buildDispositionsFile is the Build disposition ledger at a run
	// worktree's root (.shachar/scripts/validate_build_disposition.py).
	buildDispositionsFile = "build-dispositions.json"
	// researchDispositionsFile is the Research review ledger inside an
	// OpenSpec change directory.
	researchDispositionsFile = "review-dispositions.md"
	// researchFindingsFile is the run-directory file captureResearchFindings
	// writes and readResearchFindings reads.
	researchFindingsFile = "review-findings.research.json"
	// reviewLedgerMaxBytes bounds every ledger read; a larger file is an error.
	reviewLedgerMaxBytes = 1 << 20
	// reviewGate is the only build-dispositions gate whose findings count.
	reviewGate = "review-gate"
	// researchWorkflowValue is the molecule root's workflow metadata value of
	// a Research run (research_lifecycle.py _record_research_root).
	researchWorkflowValue = "research"

	// The research:* counts keys review-findings.research.json carries.
	researchCritical = "research:critical"
	researchMaterial = "research:material"
	researchAdvisory = "research:advisory"
)

// buildSeverityKeys maps a review-gate finding severity to its counts key.
var buildSeverityKeys = map[string]string{
	"must-fix":   events.RunReviewFindingsBuildMustFix,
	"should-fix": events.RunReviewFindingsBuildShouldFix,
	"nit":        events.RunReviewFindingsBuildNit,
}

// researchClassification is the classification line of a disposition-round
// finding; its group is the counted value.
var researchClassification = regexp.MustCompile(`^\s*classification:\s*(critical|material|advisory)\s*$`)

// buildLedger is the part of build-dispositions.json the counter decodes:
// gate, round and each finding's severity, nothing else.
type buildLedger struct {
	Dispositions []struct {
		Gate    string `json:"gate"`
		Round   *int64 `json:"round"`
		Entries []struct {
			Findings []struct {
				Severity string `json:"severity"`
			} `json:"findings"`
		} `json:"entries"`
	} `json:"dispositions"`
}

// errUnknownSeverity is a review-gate finding whose severity is none of
// must-fix, should-fix or nit. The value itself is never quoted.
var errUnknownSeverity = errors.New("review-gate finding has an unknown severity")

// buildFindingCounts counts body, a build-dispositions.json, into
// build:must-fix, build:should-fix and build:nit (all three always present)
// over the records whose gate is review-gate, and rounds = the number of
// distinct round integers among those records (a review-gate record without
// one adds no round). Any other gate is ignored. An unknown severity, a body
// that is not the ledger's JSON shape, or one past 1 MiB is an error and
// nothing is counted.
func buildFindingCounts(body []byte) (map[string]int64, int64, error) {
	if len(body) > reviewLedgerMaxBytes {
		return nil, 0, fmt.Errorf("%s is larger than %d bytes", buildDispositionsFile, reviewLedgerMaxBytes)
	}
	var ledger buildLedger
	if err := json.Unmarshal(body, &ledger); err != nil {
		return nil, 0, fmt.Errorf("%s is not a disposition ledger: %w", buildDispositionsFile, err)
	}
	counts := map[string]int64{}
	for _, key := range buildSeverityKeys {
		counts[key] = 0
	}
	rounds := map[int64]struct{}{}
	for _, record := range ledger.Dispositions {
		if record.Gate != reviewGate {
			continue
		}
		if record.Round != nil {
			rounds[*record.Round] = struct{}{}
		}
		for _, entry := range record.Entries {
			for _, finding := range entry.Findings {
				key, ok := buildSeverityKeys[finding.Severity]
				if !ok {
					return nil, 0, errUnknownSeverity
				}
				counts[key]++
			}
		}
	}
	return counts, int64(len(rounds)), nil
}

// researchFindingCounts counts body, a review-dispositions.md, the way
// validate_execution_record.py _collect_disposition_blocks reads it: a block
// starts at a line exactly "```yaml disposition-round" and runs to the next
// line exactly "```" (or the end of the text); rounds is the number of
// blocks, and every block line matching researchClassification adds one to
// research:<value>. All three keys are always present.
func researchFindingCounts(body []byte) (map[string]int64, int64) {
	counts := map[string]int64{researchCritical: 0, researchMaterial: 0, researchAdvisory: 0}
	var rounds int64
	inBlock := false
	for _, raw := range bytes.Split(body, []byte("\n")) {
		line := strings.TrimSuffix(string(raw), "\r")
		switch {
		case !inBlock && line == "```yaml disposition-round":
			inBlock = true
			rounds++
		case inBlock && line == "```":
			inBlock = false
		case inBlock:
			if m := researchClassification.FindStringSubmatch(line); m != nil {
				counts["research:"+m[1]]++
			}
		}
	}
	return counts, rounds
}

// readLedger reads path, refusing anything but a regular file (opened
// non-blocking, so a FIFO planted at the path cannot stall the tick) and
// anything past reviewLedgerMaxBytes. A missing file is fs.ErrNotExist.
func readLedger(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	body, err := io.ReadAll(io.LimitReader(f, reviewLedgerMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > reviewLedgerMaxBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), reviewLedgerMaxBytes)
	}
	return body, nil
}

// reviewProjection is what run.review_findings carries: counts and rounds.
type reviewProjection struct {
	counts map[string]int64
	rounds int64
}

func (p reviewProjection) equal(other reviewProjection) bool {
	return p.rounds == other.rounds && maps.Equal(p.counts, other.counts)
}

// reviewSample is one run's sampling memory: the modification time of the
// build-dispositions.json last read (seen false: none yet) and the
// projection last journaled (journaled false: none yet).
type reviewSample struct {
	mtime     time.Time
	seen      bool
	last      reviewProjection
	journaled bool
}

// sampleReviewFindings journals run.review_findings for each active run of
// board whose worktree (run.Worktree, as dropWorktree resolves it) holds a
// build-dispositions.json whose counts or rounds differ from the run's last
// journaled ones. A file absent or unchanged since the last read (same
// modification time) costs nothing more than the stat; a file that does not
// parse is a report error and is not read again until it changes. The cache
// lives in s.reviewSamples; a cold entry is filled from the run's last
// run.review_findings record, so a restart never journals a repeat. Since it
// runs every tick, counts journaled before a Build `report` step removes the
// worktree outlive the worktree. Entries of runs this board shows no longer
// active, or whose run directory is gone (archived), are dropped first.
func (s *Scheduler) sampleReviewFindings(board model.Board, report *TickReport) {
	if s.reviewSamples == nil {
		s.reviewSamples = map[string]reviewSample{}
	}
	s.pruneReviewSamples(board)
	for _, run := range board.Active() {
		s.sampleRun(run, report)
	}
}

// sampleRun samples one active run's build-dispositions.json for
// sampleReviewFindings, journaling run.review_findings when its counts or
// rounds differ from the run's last journaled ones.
func (s *Scheduler) sampleRun(run model.RunState, report *TickReport) {
	if run.Worktree == "" {
		return
	}
	path := filepath.Join(run.Worktree, buildDispositionsFile)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return
	}
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot stat %s: %v", run.RunID, buildDispositionsFile, err))
		return
	}
	sample, ok := s.cachedReviewSample(run.RunID, report)
	if !ok || (sample.seen && info.ModTime().Equal(sample.mtime)) {
		return
	}
	counts, rounds, err := readBuildFindings(path)
	if err != nil {
		sample.mtime, sample.seen = info.ModTime(), true
		s.reviewSamples[run.RunID] = sample
		report.Errors = append(report.Errors, fmt.Sprintf("%s: review findings not counted: %v", run.RunID, err))
		return
	}
	if sample, ok = s.journalReviewFindings(run.RunID, sample, reviewProjection{counts: counts, rounds: rounds}, report); !ok {
		return
	}
	sample.mtime, sample.seen = info.ModTime(), true
	s.reviewSamples[run.RunID] = sample
}

// cachedReviewSample is runID's cache entry, filled from the journal when
// cold; ok is false (and the error reported) when the cold fill fails.
func (s *Scheduler) cachedReviewSample(runID string, report *TickReport) (reviewSample, bool) {
	if sample, cached := s.reviewSamples[runID]; cached {
		return sample, true
	}
	sample, err := s.coldReviewSample(runID)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", runID, err))
		return reviewSample{}, false
	}
	s.reviewSamples[runID] = sample
	return sample, true
}

// journalReviewFindings journals next for runID unless it equals the
// sample's last journaled projection, returning the updated sample; ok is
// false (and the error reported) when the record fails, so the mtime is not
// remembered and the next tick tries again.
func (s *Scheduler) journalReviewFindings(runID string, sample reviewSample, next reviewProjection, report *TickReport) (reviewSample, bool) {
	if sample.journaled && next.equal(sample.last) {
		return sample, true
	}
	data := map[string]any{
		events.RunReviewFindingsCountsKey: countsData(next.counts),
		events.RunReviewFindingsRoundsKey: next.rounds,
	}
	if _, err := s.Store.Record(runID, events.RunReviewFindings, data, events.ActorScheduler); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not journal review findings: %v", runID, err))
		return sample, false
	}
	sample.last, sample.journaled = next, true
	return sample, true
}

// readBuildFindings reads and counts the ledger at path.
func readBuildFindings(path string) (map[string]int64, int64, error) {
	body, err := readLedger(path)
	if err != nil {
		return nil, 0, err
	}
	return buildFindingCounts(body)
}

// countsData is counts as journal data.
func countsData(counts map[string]int64) map[string]any {
	out := make(map[string]any, len(counts))
	for key, n := range counts {
		out[key] = n
	}
	return out
}

// pruneReviewSamples drops the cache entries of runs that board shows but
// not active (released, finished) and of runs whose directory is gone
// (archived). A run of another domain a conductor serves is not on this
// board and keeps its entry while its directory stands.
func (s *Scheduler) pruneReviewSamples(board model.Board) {
	for runID := range s.reviewSamples {
		if run, onBoard := board.Runs[runID]; onBoard && !run.Active() {
			delete(s.reviewSamples, runID)
			continue
		}
		if _, err := os.Stat(s.Config.RunDir(runID)); errors.Is(err, fs.ErrNotExist) {
			delete(s.reviewSamples, runID)
		}
	}
}

// coldReviewSample is the sample a run starts with when the cache has none:
// no file read yet, and the projection of the run's last well-formed
// run.review_findings record, if any.
func (s *Scheduler) coldReviewSample(runID string) (reviewSample, error) {
	var sample reviewSample
	err := journal.IterEvents(s.Store.JournalPath(runID), func(record events.Event) bool {
		if record.Event != events.RunReviewFindings {
			return true
		}
		if last, ok := projectionOf(record.Data); ok {
			sample.last, sample.journaled = last, true
		}
		return true
	})
	if err != nil {
		return reviewSample{}, fmt.Errorf("cannot read the last review findings: %w", err)
	}
	return sample, nil
}

// projectionOf reads a run.review_findings record's data; ok is false for a
// shape this file never writes.
func projectionOf(data map[string]any) (reviewProjection, bool) {
	raw, ok := data[events.RunReviewFindingsCountsKey].(map[string]any)
	if !ok {
		return reviewProjection{}, false
	}
	rounds, ok := events.IntValue(data[events.RunReviewFindingsRoundsKey])
	if !ok {
		return reviewProjection{}, false
	}
	counts := make(map[string]int64, len(raw))
	for key, value := range raw {
		n, ok := events.IntValue(value)
		if !ok {
			return reviewProjection{}, false
		}
		counts[key] = n
	}
	return reviewProjection{counts: counts, rounds: rounds}, true
}

// researchFindings is review-findings.research.json.
type researchFindings struct {
	Counts map[string]int64 `json:"counts"`
	Rounds *int64           `json:"rounds"`
}

// captureResearchFindings writes <runDir>/review-findings.research.json from
// the Research run's <worktree>/openspec/changes/<change>/review-dispositions.md:
// {"counts": {research:critical, research:material, research:advisory},
// "rounds": n}, mode 0600, through a temporary file renamed into place. It
// writes nothing and returns nil (a gap) when run is not a Research run, has
// no worktree, no change can be named from tracker metadata, or the ledger
// is absent. An unsafe change name, an unreadable or oversized ledger, a
// tracker read failure and a failed write are errors.
//
// The change comes from rec's openspec_change metadata. When rec carries
// none, it is taken from the molecule roots the scheduler's journal declares
// this run poured (the same declarations reap's molecule guard reads),
// through the existing beads Show: a root counts only when its metadata says
// workflow=research and goal_bead is this run's bead, exactly what
// research_lifecycle.py stamps on the root it pours; the change is used only
// when every such root names the same one. No root, no qualifying root, or
// roots disagreeing is a gap: the change is never guessed from the worktree
// directory listing.
func (s *Scheduler) captureResearchFindings(run model.RunState, rec beads.Record) error {
	if !run.IsResearch() || run.Worktree == "" {
		return nil
	}
	change, ok := openSpecChangeOf(rec)
	if !ok {
		var err error
		if change, ok, err = s.researchRootChange(run); err != nil || !ok {
			return err
		}
	}
	if !safeOpenSpecChange.MatchString(change) {
		return fmt.Errorf("%s: openspec_change %q is not a valid change name", run.RunID, change)
	}
	body, err := readLedger(filepath.Join(run.Worktree, "openspec", "changes", change, researchDispositionsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%s: cannot read %s: %w", run.RunID, researchDispositionsFile, err)
	}
	counts, rounds := researchFindingCounts(body)
	out, err := json.Marshal(researchFindings{Counts: counts, Rounds: &rounds})
	if err != nil {
		return err
	}
	if err := writePrivateAtomic(filepath.Join(s.Config.RunDir(run.RunID), researchFindingsFile), out); err != nil {
		return fmt.Errorf("%s: cannot write %s: %w", run.RunID, researchFindingsFile, err)
	}
	return nil
}

// researchRootChange is the openspec_change of the Research molecule root
// this run declared, by captureResearchFindings' rule; ok is false for none
// or for roots that disagree.
func (s *Scheduler) researchRootChange(run model.RunState) (string, bool, error) {
	ledger, err := s.Store.LoadRun(config.SchedulerRunID)
	if err != nil {
		return "", false, err
	}
	declared := model.Board{}.WithMoleculeDeclarations(ledger.MoleculeDeclarations)
	found := ""
	for _, root := range declared.MoleculeRootsDeclaredBy(run.RunID) {
		record, err := s.Beads.Show(root)
		if errors.Is(err, beads.ErrNotFound) {
			continue
		}
		if err != nil {
			return "", false, fmt.Errorf("%s: bd could not read molecule %s: %w", run.RunID, root, err)
		}
		if metadataString(record, "workflow") != researchWorkflowValue ||
			metadataString(record, "goal_bead") != run.BeadID {
			continue
		}
		change, ok := openSpecChangeOf(record)
		if !ok {
			continue
		}
		if found != "" && found != change {
			return "", false, nil
		}
		found = change
	}
	return found, found != "", nil
}

// metadataString is rec's metadata key when it holds a string, else "".
func metadataString(rec beads.Record, key string) string {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(rec.Metadata, &fields); err != nil {
		return ""
	}
	var value string
	if err := json.Unmarshal(fields[key], &value); err != nil {
		return ""
	}
	return value
}

// writePrivateAtomic replaces path with data (mode 0600) through a
// temporary file in the same directory.
func writePrivateAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// readResearchFindings reads <runDir>/review-findings.research.json; ok is
// false when it is absent or malformed (not exactly the three research:*
// counts and a rounds, each a non-negative integer).
func readResearchFindings(runDir string) (map[string]int64, int64, bool) {
	body, err := readLedger(filepath.Join(runDir, researchFindingsFile))
	if err != nil {
		return nil, 0, false
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var file researchFindings
	if err := decoder.Decode(&file); err != nil || file.Rounds == nil || *file.Rounds < 0 {
		return nil, 0, false
	}
	if len(file.Counts) != 3 {
		return nil, 0, false
	}
	for _, key := range []string{researchCritical, researchMaterial, researchAdvisory} {
		if n, present := file.Counts[key]; !present || n < 0 {
			return nil, 0, false
		}
	}
	return file.Counts, *file.Rounds, true
}
