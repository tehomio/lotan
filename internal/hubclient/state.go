package hubclient

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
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

	mu       sync.Mutex
	baseline map[string]bool // runs already bead-closed when the session began
	closed   []string        // beads closed this session, oldest first
	seen     map[string]bool // run ids already in closed
}

// Compose collects the board and maps it to a RepoState. A tracker failure is
// carried as the view's tracker error; hc unreachable only leaves runs
// without a terminal.
func (s *StateSource) Compose(ctx context.Context) (*hubpb.RepoState, error) {
	board, err := s.Store.LoadBoard()
	if err != nil {
		return nil, err
	}
	now := s.clock()
	in := webview.Inputs{
		Board: board, Registration: registeredFleet(s.Config), Selection: s.Config.Selection,
		Mode: s.Config.SelectionMode(), Now: now, RefreshSeconds: DefaultRefreshInterval.Seconds(),
		Terminals: s.localTerminals(ctx),
	}
	in.Unfinished, err = s.Beads.Unfinished()
	if err == nil {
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
	return &hubpb.RepoState{Board: view, ClosedThisSession: s.closedThisSession(board), ComposedAt: events.FormatTS(now)}, nil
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

// closedThisSession tracks the runs whose bead closed since the first
// Compose: runs already bead-closed then are the baseline and never listed;
// every run seen bead-closed later is listed once, in the order first seen,
// even after it is reaped off the board.
func (s *StateSource) closedThisSession(board model.Board) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(board.Runs))
	for id, r := range board.Runs {
		if r.BeadClosed {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if s.baseline == nil {
		s.baseline, s.seen = map[string]bool{}, map[string]bool{}
		for _, id := range ids {
			s.baseline[id] = true
		}
	}
	for _, id := range ids {
		if s.baseline[id] || s.seen[id] {
			continue
		}
		s.seen[id] = true
		s.closed = append(s.closed, board.Runs[id].BeadID)
	}
	return append([]string{}, s.closed...)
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
