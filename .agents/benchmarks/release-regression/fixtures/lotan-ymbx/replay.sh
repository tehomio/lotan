#!/usr/bin/env bash
# Tier A replay of lotan-ymbx (escaped in v0.14.7): the deploy-regression defect event id was derived
# from the soak id alone, so one soak reported twice hit hub_defect_events.event_id UNIQUE ("defects
# flow was not told of the rollback"). Two reports of one soak must each be recorded under their own id.
#
# Drives the exported contract only: an external-package probe builds a hubsupervisor.Host over a real
# SQLite hubstore and calls (*Host).DeployRegression twice for the same soak. The probe is injected with
# `go test -overlay` from a private $TMPDIR directory, so the checkout is never written to (a SIGKILL on
# timeout bypasses EXIT traps, and must not leave a stray test file in the tree).
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)
cd "$repo"

tmp=$(mktemp -d "${TMPDIR:-/tmp}/lotan-ymbx-replay-XXXXXX")
trap 'rm -rf "$tmp"' EXIT
probe=$tmp/zz_replay_lotan_ymbx_test.go
cat > "$probe" <<'GO'
package hubsupervisor_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

type replayTracker struct {
	mu   sync.Mutex
	next int
}

func (*replayTracker) Unfinished() ([]beads.Record, error) { return nil, nil }
func (t *replayTracker) Create(doltbeads.CreateBeadRequest) (beads.Record, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.next++
	return beads.Record{ID: "r1-bug" + string(rune('0'+t.next)), Status: beads.StatusOpen}, nil
}
func (*replayTracker) AddLabel(string, string) error     { return nil }
func (*replayTracker) StatusOf(string) (string, error)   { return beads.StatusOpen, nil }

type replaySink struct{}

func (replaySink) SendSupervisorWake(context.Context, *hubpb.SupervisorWake) (int, error) { return 1, nil }

func TestReplayLotanYmbxEverySoakReportGetsItsOwnEventID(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "r1", RepoName: "r1"}); err != nil {
		t.Fatal(err)
	}
	policy := config.DefaultSupervisorDefects()
	policy.DrainMode = config.AlertDrainBeadOnly
	tracker := &replayTracker{}
	adapter := &hubsupervisor.HubDefectsAdapter{
		Repos:    st,
		Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return tracker, nil },
		Policy:   policy,
	}
	cfg := config.DefaultSupervisor()
	cfg.Defects.Enabled, cfg.Defects.DrainMode = true, config.AlertDrainBeadOnly
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	h, err := hubsupervisor.New(hubsupervisor.Options{
		Config:  cfg,
		Flows:   []supervisorflows.Flow{&supervisorflows.DefectsFlow{Store: st, Beads: adapter, Origins: adapter, Targets: adapter.Targets}},
		Defects: adapter,
		Sink:    replaySink{},
		Now:     func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	soak := hubstore.DeploySoak{
		SoakID: "soak-ymbx", HubRepoID: "r1", Adapter: "adapter-a", DeploySHA: "ec9bf876573ab5e42d7e563567efb42e712ab727",
		PreviousSHA: "good-old", Status: string(defects.SoakRolledBack), StartedAt: now, SoakEndsAt: now, ErrorThreshold: 1,
	}
	if err := st.UpsertDeploySoak(ctx, soak); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 2; i++ {
		if err := h.DeployRegression(ctx, "r1", soak, "post-deploy verification failed"); err != nil {
			t.Fatalf("report %d of one soak failed (a duplicate event_id hits hub_defect_events.event_id UNIQUE): %v", i, err)
		}
		now = now.Add(time.Minute)
	}
	list, err := st.ListDefects(ctx, hubstore.DefectFilter{HubRepoID: "r1"})
	if err != nil || len(list) != 1 {
		t.Fatalf("defects = %+v, %v; want the two reports collapsed onto one defect", list, err)
	}
	evs, err := st.ListDefectEvents(ctx, list[0].DefectID, 10)
	if err != nil || len(evs) != 2 || evs[0].EventID == evs[1].EventID {
		t.Fatalf("defect events = %+v, %v; want two events with distinct ids", evs, err)
	}
}
GO
gofmt -w "$probe"
overlay=$tmp/overlay.json
printf '{"Replace":{"%s":"%s"}}\n' "$repo/internal/hubsupervisor/zz_replay_lotan_ymbx_test.go" "$probe" > "$overlay"

log=$tmp/test.log
name=TestReplayLotanYmbxEverySoakReportGetsItsOwnEventID
if ! go test -count=1 -v -overlay "$overlay" -run "^$name\$" ./internal/hubsupervisor >"$log" 2>&1; then
  tail -n 40 "$log" >&2
  echo "replay FAILED: lotan-ymbx escape is back (or the probe no longer compiles)" >&2
  exit 1
fi
grep -q -- "--- PASS: $name " "$log" || { echo "replay FAILED: lotan-ymbx probe did not run and pass" >&2; exit 1; }
echo "replay ok: lotan-ymbx"
