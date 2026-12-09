// Late-signal evaluation reads reverts and escaped-defect links at report time.

package baseline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

// RevertSource finds revert commit times for merge SHAs.
type RevertSource interface {
	RevertsOf([]string, time.Time) (map[string]time.Time, error)
}

// Fix is a linked escaped-defect bead.
type Fix struct {
	ID        string
	CreatedAt time.Time
}

// LinkSource finds fixes caused by each goal bead.
type LinkSource interface {
	CausedBy([]string) (map[string][]Fix, error)
}

// LateSignalSources supplies the independent report-time sources.
type LateSignalSources struct {
	Reverts RevertSource
	Links   LinkSource
}

// LateSignal describes the observed window and its eligibility.
type LateSignal struct {
	WindowOpen, Eligible, Reverted bool
	EscapedDefects                 int
	Unavailable                    []string
}

// EvaluateLateSignals returns one signal per record, keyed by Record.Run.
func EvaluateLateSignals(runs []runrecord.Record, now time.Time, sources LateSignalSources) map[string]LateSignal {
	shas, goals, earliest := lateSignalInputs(runs)
	reverts, re := fetchReverts(sources.Reverts, shas, earliest)
	links, linkErrors := fetchLinks(sources.Links, goals)
	out := make(map[string]LateSignal, len(runs))
	for _, r := range runs {
		out[r.Run] = evaluateLateSignal(r, now, reverts, re, links, linkErrors)
	}
	return out
}

func lateSignalInputs(runs []runrecord.Record) ([]string, []string, time.Time) {
	var shas, goals []string
	var earliest time.Time
	for _, r := range runs {
		if r.PR.MergedAt == nil {
			continue
		}
		if r.PR.MergeSHA != nil && *r.PR.MergeSHA != "" {
			shas = append(shas, strings.ToLower(*r.PR.MergeSHA))
			if earliest.IsZero() || r.PR.MergedAt.Before(earliest) {
				earliest = *r.PR.MergedAt
			}
		}
		if r.GoalBead != "" {
			goals = append(goals, r.GoalBead)
		}
	}
	return shas, goals, earliest
}

func fetchReverts(source RevertSource, shas []string, earliest time.Time) (map[string]time.Time, error) {
	if len(shas) == 0 {
		return nil, nil
	}
	if source == nil {
		return nil, errors.New("missing source")
	}
	return source.RevertsOf(shas, earliest)
}

func fetchLinks(source LinkSource, goals []string) (map[string][]Fix, map[string]error) {
	links := make(map[string][]Fix)
	linkErrors := make(map[string]error)
	for _, goal := range goals {
		if _, ok := linkErrors[goal]; ok {
			continue
		}
		if source == nil {
			linkErrors[goal] = errors.New("missing source")
		} else {
			result, err := source.CausedBy([]string{goal})
			linkErrors[goal] = err
			links[goal] = result[goal]
		}
	}
	return links, linkErrors
}

func evaluateLateSignal(r runrecord.Record, now time.Time, reverts map[string]time.Time, re error, links map[string][]Fix, linkErrors map[string]error) LateSignal {
	var s LateSignal
	if r.PR.MergedAt == nil {
		return s
	}
	start := *r.PR.MergedAt
	end := start.Add(30 * 24 * time.Hour)
	s.WindowOpen = end.After(now)
	within := func(t time.Time) bool { return !t.Before(start) && !t.After(end) && !t.After(now) }
	hasSHA := r.PR.MergeSHA != nil && *r.PR.MergeSHA != ""
	if hasSHA {
		applyRevert(&s, *r.PR.MergeSHA, reverts, re, within)
	}
	if r.GoalBead != "" {
		applyFixes(&s, links[r.GoalBead], linkErrors[r.GoalBead], within)
	}
	s.Eligible = hasSHA && r.GoalBead != "" && !s.WindowOpen && re == nil && linkErrors[r.GoalBead] == nil
	return s
}

func applyRevert(s *LateSignal, sha string, reverts map[string]time.Time, err error, within func(time.Time) bool) {
	if err != nil {
		s.Unavailable = append(s.Unavailable, "reverts")
	} else if t, ok := reverts[strings.ToLower(sha)]; ok && within(t) {
		s.Reverted = true
	}
}

func applyFixes(s *LateSignal, fixes []Fix, err error, within func(time.Time) bool) {
	if err != nil {
		s.Unavailable = append(s.Unavailable, "caused-by")
		return
	}
	for _, f := range fixes {
		if within(f.CreatedAt) {
			s.EscapedDefects++
		}
	}
}

const lateOutputLimit = 16 << 20
const lateTimeout = 30 * time.Second

type limitedBuffer struct{ buffer bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > lateOutputLimit-b.buffer.Len() {
		return 0, errors.New("late signal output exceeds limit")
	}
	return b.buffer.Write(p)
}
func lateCommand(dir, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), lateTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var out limitedBuffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out.buffer.Bytes(), nil
}

// GitRevertSource reads the remote default branch in a repository.
type GitRevertSource struct{ Repo string }

var revertPattern = regexp.MustCompile(`(?i)\bThis reverts commit ([0-9a-f]{40})\b`)

// RevertsOf reads the default branch once and finds matching full SHA references.
func (s GitRevertSource) RevertsOf(shas []string, since time.Time) (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	if len(shas) == 0 {
		return out, nil
	}
	data, err := lateCommand("", "git", "-C", s.Repo, "log", "--since="+since.Add(-time.Second).Format(time.RFC3339Nano), "--format=%H%x00%cI%x00%B%x00", "refs/remotes/origin/HEAD")
	if err != nil {
		return nil, err
	}
	return decodeRevertLog(data, shas)
}

func decodeRevertLog(data []byte, shas []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	wanted := make(map[string]bool, len(shas))
	for _, sha := range shas {
		wanted[strings.ToLower(sha)] = true
	}
	fields := bytes.Split(data, []byte{0})
	if len(fields)%3 != 1 || strings.TrimSpace(string(fields[len(fields)-1])) != "" {
		return nil, errors.New("invalid git log output")
	}
	for i := 0; i+2 < len(fields); i += 3 {
		t, err := time.Parse(time.RFC3339, string(fields[i+1]))
		if err != nil {
			return nil, fmt.Errorf("invalid git timestamp: %w", err)
		}
		matchReverts(string(fields[i+2]), t, wanted, out)
	}
	return out, nil
}

func matchReverts(body string, at time.Time, wanted map[string]bool, out map[string]time.Time) {
	for _, m := range revertPattern.FindAllStringSubmatch(body, -1) {
		sha := strings.ToLower(m[1])
		if old, ok := out[sha]; wanted[sha] && (!ok || at.Before(old)) {
			out[sha] = at
		}
	}
}

// BDLinkSource reads caused-by dependents in the repository's tracker.
type BDLinkSource struct{ Repo string }

// CausedBy queries each goal separately to preserve attribution.
func (s BDLinkSource) CausedBy(goals []string) (map[string][]Fix, error) {
	out := make(map[string][]Fix, len(goals))
	for _, goal := range goals {
		if _, ok := out[goal]; ok {
			continue
		}
		if goal == "" || strings.HasPrefix(goal, "-") {
			return nil, errors.New("invalid goal bead")
		}
		data, err := lateCommand(s.Repo, "bd", "dep", "list", goal, "--direction=up", "--type", "caused-by", "--json")
		if err != nil {
			return nil, err
		}
		fixes, err := decodeCausedBy(data)
		if err != nil {
			return nil, err
		}
		out[goal] = fixes
	}
	return out, nil
}
func decodeCausedBy(data []byte) ([]Fix, error) {
	var rows []struct {
		ID             string    `json:"id"`
		CreatedAt      time.Time `json:"created_at"`
		DependencyType string    `json:"dependency_type"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&rows); err != nil {
		return nil, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, errors.New("trailing JSON")
	}
	if rows == nil {
		return nil, errors.New("expected array")
	}
	fixes := make([]Fix, 0, len(rows))
	for _, r := range rows {
		if r.ID == "" || r.CreatedAt.IsZero() || r.DependencyType != "caused-by" {
			return nil, errors.New("invalid caused-by record")
		}
		fixes = append(fixes, Fix{r.ID, r.CreatedAt})
	}
	return fixes, nil
}
