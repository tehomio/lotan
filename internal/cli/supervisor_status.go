package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/webview"
)

// statusDetailBytes caps the worker- or tracker-authored text an anomaly
// summary carries; the summary reaches the LLM.
const statusDetailBytes = 200

// prodStatusCollector is the supervisorrun.StatusCollector backed by the
// repositories the supervisor spans. It reads each repository's state from the
// Hub when the repository has a client there, else (or when the Hub is
// unreachable) from the local board, and costs no LLM tokens: a healthy fleet
// reports no anomalies.
type prodStatusCollector struct {
	targets targetResolver
	// hub is nil when [server] is not enabled.
	hub  *hubAPIClient
	logf func(string, ...any)
	// skipQuestionAnomalies suppresses status:question:* wakes when the
	// prompt-pane reconciler owns pending questions through structured
	// first-line triage (lotan.supervisor.question/v1), avoiding duplicate
	// bare status wakes that race with triage.
	skipQuestionAnomalies bool

	// Seams for tests; nil uses the production composition from the local
	// board and tracker.
	localState func(ctx context.Context, t supervisorTarget) (*hubpb.RepoState, error)
	localParks func(t supervisorTarget) ([]scheduler.HumanGatedPark, error)
}

var _ supervisorrun.StatusCollector = (*prodStatusCollector)(nil)

// repoStatus is one repository's collected state.
type repoStatus struct {
	label string
	state *hubpb.RepoState
	parks []parkedRun
	// diskHold is the persisted hard-floor hold of a local repository; nil
	// when none is active (or the repository is not on this host).
	diskHold *disk.State
}

// parkedRun is a run waiting on a person.
type parkedRun struct{ run, bead, detail string }

// Collect implements supervisorrun.StatusCollector.
func (c *prodStatusCollector) Collect(ctx context.Context) (supervisorrun.StatusReport, error) {
	targets, err := c.targets.Resolve(ctx)
	if err != nil {
		return supervisorrun.StatusReport{}, fmt.Errorf("resolve repositories: %w", err)
	}
	labels := repoLabels(targets)
	var (
		statuses []repoStatus
		failures []error
	)
	for i, t := range targets {
		if ctx.Err() != nil {
			return supervisorrun.StatusReport{}, ctx.Err()
		}
		st, err := c.collectOne(ctx, t)
		if err != nil {
			c.warn("status for %s unavailable: %v", labels[i], err)
			failures = append(failures, fmt.Errorf("%s: %w", labels[i], err))
			continue
		}
		st.label = labels[i]
		statuses = append(statuses, st)
	}
	if len(statuses) == 0 && len(failures) > 0 {
		return supervisorrun.StatusReport{}, errors.Join(failures...)
	}
	return assembleStatus(statuses, c.skipQuestionAnomalies)
}

func (c *prodStatusCollector) warn(format string, args ...any) {
	if c.logf != nil {
		c.logf(format, args...)
	}
}

// collectOne reads one repository: the Hub's view when it has a client there,
// the local board when it does not (or the Hub fails and the checkout is here).
func (c *prodStatusCollector) collectOne(ctx context.Context, t supervisorTarget) (repoStatus, error) {
	var (
		state *hubpb.RepoState
		err   error
	)
	if c.hub != nil && t.ClientID != "" {
		hctx, cancel := context.WithTimeout(ctx, supervisorHubQueryTimeout)
		state, err = c.hub.State(hctx, t.ClientID)
		cancel()
		if err != nil && !t.Local {
			return repoStatus{}, err
		}
		if err != nil {
			c.warn("hub state for %s unavailable, using the local board: %v", t.RepoRoot, err)
		}
	} else if !t.Local {
		return repoStatus{}, errors.New("no hub client for a remote repository")
	}
	if state == nil {
		if state, err = c.composeLocal(ctx, t); err != nil {
			return repoStatus{}, err
		}
	}
	out := repoStatus{state: state}
	if t.Local {
		parks, err := c.parksOf(t)
		if err != nil {
			return repoStatus{}, err
		}
		for _, p := range parks {
			out.parks = append(out.parks, parkedRun{run: p.RunID, bead: p.BeadID, detail: p.Kind + ": " + p.Action})
		}
		out.diskHold = c.diskHoldOf(t)
		return out, nil
	}
	// The Hub's view carries no human-gate detail; a blocked or exhausted run
	// is the parked state it does show.
	for _, r := range state.GetBoard().GetFleet().GetAttention() {
		if r.GetKind() == webview.KindBlocked || r.GetKind() == webview.KindExhausted {
			out.parks = append(out.parks, parkedRun{run: r.GetRun(), bead: r.GetBead(), detail: r.GetKind() + ": " + r.GetReason()})
		}
	}
	return out, nil
}

// diskHoldOf is the hard-floor hold the repository's scheduler persisted in
// <stateDir>/disk-state.json, or nil when none is active. The file is local
// to the host, so only a local target has one; an unreadable file is a
// warning, never a failed collection.
func (c *prodStatusCollector) diskHoldOf(t supervisorTarget) *disk.State {
	st, err := disk.LoadState(t.Config.StateDir)
	if err != nil {
		c.warn("disk state for %s unavailable: %v", t.RepoRoot, err)
		return nil
	}
	if !st.HoldActive {
		return nil
	}
	return &st
}

func (c *prodStatusCollector) composeLocal(ctx context.Context, t supervisorTarget) (*hubpb.RepoState, error) {
	if c.localState != nil {
		return c.localState(ctx, t)
	}
	src := &hubclient.StateSource{
		Store: store.New(t.Config, nil), Beads: beads.NewCLIWithDir(nil, trackerDirFor(t.Config)),
		Config: t.Config, HC: hcrpc.New(hcrpc.SocketPath(nil)), Clock: events.Utcnow,
	}
	return src.Compose(ctx)
}

func (c *prodStatusCollector) parksOf(t supervisorTarget) ([]scheduler.HumanGatedPark, error) {
	if c.localParks != nil {
		return c.localParks(t)
	}
	board, err := store.New(t.Config, nil).LoadBoard()
	if err != nil {
		return nil, err
	}
	return scheduler.HumanGatedParks(board), nil
}

// assembleStatus builds the report from the collected repositories: the
// DrainView table (protojson, the form the hub bridge decodes), one summary line
// per repository, and one anomaly per distinct condition that needs attention.
func assembleStatus(statuses []repoStatus, skipQuestionAnomalies bool) (supervisorrun.StatusReport, error) {
	var (
		rep       supervisorrun.StatusReport
		lines     []string
		seenKey   = map[string]bool{}
		anomalies []supervisorrun.Anomaly
	)
	note := func(key, summary string) {
		if seenKey[key] {
			return
		}
		seenKey[key] = true
		anomalies = append(anomalies, supervisorrun.Anomaly{Key: key, Summary: summary})
	}
	for _, s := range statuses {
		board := s.state.GetBoard()
		for _, d := range board.GetDrains() {
			raw, err := protojson.Marshal(d)
			if err != nil {
				return supervisorrun.StatusReport{}, fmt.Errorf("encode drain %s: %w", d.GetId(), err)
			}
			rep.Instances = append(rep.Instances, json.RawMessage(raw))
		}
		fleet := board.GetFleet()
		lines = append(lines, fmt.Sprintf("%s: %d drains, %d running, %d attention, %d questions",
			s.label, len(board.GetDrains()), len(fleet.GetInProgress()), len(fleet.GetAttention()), len(fleet.GetQuestions())))
		if sch := board.GetScheduler(); sch.GetFailing() {
			note("status:sched:"+s.label, supervisorflows.Scrub(fmt.Sprintf("%s: scheduler ticks failing since %s: %s",
				s.label, sch.GetFailingSince(), sch.GetError()), statusDetailBytes))
		}
		if h := s.diskHold; h != nil {
			// One key per repository: the runner wakes once per hold episode and
			// again only after the hold has cleared and returned.
			note("status:disk:"+s.label, supervisorflows.Scrub(fmt.Sprintf(
				"%s: disk hard-floor hold is active, new spawns are held: %s", s.label, h.HoldReason), statusDetailBytes))
		}
		for _, p := range s.parks {
			note("status:parked:"+s.label+":"+p.run, supervisorflows.Scrub(fmt.Sprintf("%s: run %s (bead %s) is parked and needs a person: %s",
				s.label, p.run, p.bead, p.detail), statusDetailBytes))
		}
		if !skipQuestionAnomalies {
			for _, q := range fleet.GetQuestions() {
				note("status:question:"+s.label+":"+q.GetRun()+":"+q.GetQuestionId(), supervisorflows.Scrub(fmt.Sprintf(
					"%s: run %s has an unanswered question %s", s.label, q.GetRun(), q.GetQuestionId()), statusDetailBytes))
			}
		}
		for _, d := range board.GetDrains() {
			if d.GetCloseout().GetStage() == string(model.CloseoutReleaseFailed) {
				note("status:closeout:"+s.label+":"+d.GetId(), supervisorflows.Scrub(fmt.Sprintf(
					"%s: closeout of %s is release-failed: %s", s.label, d.GetId(), d.GetCloseout().GetDetail()), statusDetailBytes))
			}
			if !d.GetDone() && d.GetWedged() && d.GetId() != "" && d.GetKind() != string(drains.KindBead) {
				msg := fmt.Sprintf("%s: epic drain %s is wedged", s.label, d.GetId())
				if reason := d.GetWedgedReason(); reason != "" {
					msg += ": " + reason
				}
				note("status:wedged:"+s.label+":"+d.GetId(), supervisorflows.Scrub(msg, statusDetailBytes))
			}
		}
	}
	slices.SortFunc(anomalies, func(a, b supervisorrun.Anomaly) int { return strings.Compare(a.Key, b.Key) })
	rep.Anomalies = anomalies
	rep.SummaryText = strings.Join(lines, "\n")
	if rep.SummaryText == "" {
		rep.SummaryText = "no repositories"
	}
	return rep, nil
}

// repoLabels names each target for summaries and anomaly keys: the checkout's
// base name, made unambiguous with the repository key (else the client id)
// when two targets share one.
func repoLabels(targets []supervisorTarget) []string {
	short := func(s string) string {
		if len(s) > 8 {
			return s[:8]
		}
		return s
	}
	base := make([]string, len(targets))
	count := map[string]int{}
	for i, t := range targets {
		switch {
		case t.RepoRoot != "":
			base[i] = filepath.Base(t.RepoRoot)
		case t.RepoKey != "":
			base[i] = short(t.RepoKey)
		default:
			base[i] = short(t.ClientID)
		}
		count[base[i]]++
	}
	out := make([]string, len(targets))
	for i, t := range targets {
		out[i] = base[i]
		if count[base[i]] > 1 {
			id := t.RepoKey
			if t.ClientID != "" && !t.Local {
				id = t.ClientID
			}
			out[i] += "@" + short(id)
		}
	}
	return out
}
