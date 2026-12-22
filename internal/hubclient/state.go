package hubclient

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/prompts"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/webview"
)

// DefaultRefreshInterval is how often the state is recomposed (and pushed
// when it changed).
const DefaultRefreshInterval = 10 * time.Second

// StateSource composes the RepoState the client pushes.
type StateSource struct {
	Store  *store.Store
	Beads  beads.Client
	Config config.Config
	// HC lists the local terminals for the run-terminal join; nil joins none.
	HC    *hcrpc.Client
	Clock func() time.Time
}

// Compose collects the board and maps it to a RepoState. A tracker failure is
// carried as the view's tracker error; hc unreachable only leaves runs
// without a terminal.
func (s *StateSource) Compose(ctx context.Context) (*hubpb.RepoState, error) {
	board, err := s.Store.LoadBoard()
	if err != nil {
		return nil, err
	}
	workerMode := s.Config.Server.Mode == config.ServerModeWorker
	if workerMode {
		// Hub-worker mode uses shared hub_drains on lotan-server; never
		// measure or serialize stale pre-hub local journal drains.
		board.Focuses = nil
	}
	now := s.clock()
	in := webview.Inputs{
		Board: board, Registration: registeredFleet(s.Config), Selection: s.Config.Selection,
		Mode: s.Config.SelectionMode(), Now: now, RefreshSeconds: DefaultRefreshInterval.Seconds(),
		Terminals: s.localTerminals(ctx),
	}
	in.Unfinished, err = s.Beads.Unfinished()
	if err == nil && !workerMode {
		var report drainstatus.Report
		report, err = drainstatus.Measure(drains.Entries(board), string(in.Mode), s.Beads)
		in.Drains = report.Entries
	}
	if err == nil {
		in.ResearchGoals, err = s.Beads.ResearchGoals()
	}
	if err == nil {
		in.ResearchFindings = webview.FindingRecords(in.Unfinished)
	}
	in.TrackerErr = err
	view, err := BoardView(webview.Compose(in))
	if err != nil {
		return nil, err
	}
	return &hubpb.RepoState{
		Board:                      view,
		ClosedThisSession:          s.closedLast24h(board, now),
		ComposedAt:                 events.FormatTS(now),
		SupervisorSkillFingerprint: prompts.Resolve(s.Config).SupervisorSkill,
	}, nil
}

func (s *StateSource) clock() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now().UTC()
}

// localTerminals is the addresses of the live terminals on the local core.
func (s *StateSource) localTerminals(ctx context.Context) []string {
	if s.HC == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	list, err := s.HC.List(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, t := range list.Terminals {
		if machine, _ := hcrpc.SplitAddress(t.Address); machine == "" && t.State == "live" {
			out = append(out, t.Address)
		}
	}
	return out
}

// closedWindow is how far back the closed list reaches.
const closedWindow = 24 * time.Hour

// closedLast24h lists the beads closed in the trailing 24 hours, newest
// first: the runs archived as reaped (or done) within the window, read from
// archive/ so the list survives both the reap that moves a closed run off the
// board and a loop restart, plus any active run whose bead is closed but is
// still held on the board. Unreadable archive entries are skipped.
func (s *StateSource) closedLast24h(board model.Board, now time.Time) []string {
	latest := map[string]time.Time{}
	note := func(bead string, ts time.Time) {
		if bead == "" || ts.Before(now.Add(-closedWindow)) || ts.After(now) {
			return
		}
		if prev, ok := latest[bead]; !ok || ts.After(prev) {
			latest[bead] = ts
		}
	}
	entries, _ := os.ReadDir(s.Config.ArchiveDir()) // a missing archive is empty
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(s.Config.ArchiveDir(), e.Name())
		body, err := os.ReadFile(filepath.Join(dir, archive.SummaryFilename))
		if err != nil {
			continue
		}
		var sum struct {
			BeadID      string `json:"bead_id"`
			Stage       string `json:"stage"`
			Lifecycle   string `json:"lifecycle"`
			LastEventTS string `json:"last_event_ts"`
		}
		if json.Unmarshal(body, &sum) != nil || (sum.Lifecycle != string(model.LifecycleReaped) && sum.Stage != "done") {
			continue
		}
		ts, err := time.Parse(time.RFC3339, sum.LastEventTS)
		if err != nil {
			info, statErr := e.Info()
			if statErr != nil {
				continue
			}
			ts = info.ModTime()
		}
		note(sum.BeadID, ts)
	}
	for _, r := range board.Runs {
		if !r.BeadClosed {
			continue
		}
		ts, err := time.Parse(time.RFC3339, r.LastEventTS)
		if err != nil {
			ts = now
		}
		note(r.BeadID, ts)
	}
	ids := make([]string, 0, len(latest))
	for id := range latest {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if !latest[ids[i]].Equal(latest[ids[j]]) {
			return latest[ids[i]].After(latest[ids[j]])
		}
		return ids[i] < ids[j]
	})
	return ids
}

// boardJSON decodes the view's JSON by field name; unknown fields are
// dropped so a view field the proto lacks never fails a push.
var boardJSON = protojson.UnmarshalOptions{DiscardUnknown: true}

// BoardView maps a webview.View onto hubpb.BoardView field for field: the
// proto mirrors the view's JSON names, so the view's JSON decodes directly.
func BoardView(v webview.View) (*hubpb.BoardView, error) {
	return boardView(v, boardJSON)
}

func boardView(v webview.View, opts protojson.UnmarshalOptions) (*hubpb.BoardView, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out hubpb.BoardView
	if err := opts.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("map board view: %w", err)
	}
	return &out, nil
}
