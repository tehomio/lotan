package hubcmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasesoak"
)

func TestHubProcessReadsItsOwnVersionAndHealth(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	t.Cleanup(srv.Close)
	started := time.Now()
	p := &hubProcess{version: "v0.17.0", bootID: "boot-1", startedAt: started, healthURL: func() string { return srv.URL }}

	rt, err := p.ReadRuntime(context.Background())
	if err != nil || rt.Version != "0.17.0" || !rt.Healthy || rt.BootID != "boot-1" || !rt.StartedAt.Equal(started) {
		t.Fatalf("ReadRuntime = %+v, %v, want the running version, healthy, with its boot", rt, err)
	}
	if proc, err := p.ReadProcess(context.Background()); err != nil || proc.BootID != "boot-1" {
		t.Fatalf("ReadProcess = %+v, %v", proc, err)
	}

	status = http.StatusInternalServerError
	if h, err := p.CheckHealth(context.Background()); err != nil || h.Healthy {
		t.Fatalf("CheckHealth on a 500 = %+v, %v, want unhealthy", h, err)
	}
	srv.Close()
	if h, err := p.CheckHealth(context.Background()); err != nil || h.Healthy {
		t.Fatalf("CheckHealth with no listener = %+v, %v, want an unhealthy reading", h, err)
	}
	// Before the listener is bound nothing can be read: missing data, not a pass.
	if _, err := (&hubProcess{}).CheckHealth(context.Background()); err == nil {
		t.Fatal("CheckHealth without an address succeeded")
	}
}

func TestSoakReadersReportLiveClientsStuckWorkAlertsAndDrainProgress(t *testing.T) {
	now := time.Now()
	board := func(workable, closed int32, stages ...string) *hubpb.RepoState {
		fleet := &hubpb.FleetView{}
		for i, s := range stages {
			fleet.Attention = append(fleet.Attention, &hubpb.RunView{Run: s + string(rune('a'+i)), Stage: s})
		}
		// The same run on both lists counts once.
		fleet.InProgress = append(fleet.InProgress, fleet.Attention...)
		return &hubpb.RepoState{Board: &hubpb.BoardView{Drains: []*hubpb.DrainView{{Workable: workable, Closed: closed}}, Fleet: fleet}}
	}
	reg := &fakeSoakRegistry{
		clients: []*hubpb.ClientInfo{
			liveClient("w1", "org/app"),
			{ClientId: "stale", HubRepoId: "org/app", Status: hubpb.ClientStatus_CLIENT_STATUS_STALE},
			liveClient("nostate", "org/app"),
		},
		supervisors: []*hubpb.SupervisorInfo{
			{SupervisorId: "s1", Status: hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE},
			{SupervisorId: "s2", Status: hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE},
		},
		states: map[string]*hubpb.RepoState{"w1": board(3, 5, "stalled", "exhausted", "stalled")},
	}
	store := &fakeSoakStore{
		expired: []hubstore.Lease{{Workflow: "build"}, {Workflow: events.WorkflowAcceptance}},
		leases:  []hubstore.Lease{{HubRepoID: "org/app", UpdatedAt: now.Add(time.Hour)}, {HubRepoID: "org/app", UpdatedAt: now.Add(-time.Hour)}},
		defects: []hubstore.Defect{
			{DefectID: "d1", HubRepoID: "org/app", Status: "open", Title: "boom", Service: "lotan"},
			{DefectID: "d2", HubRepoID: "org/app", Status: "resolved"},
			{DefectID: "d3", HubRepoID: "org/other", Status: "open"},
		},
	}
	r := &soakReaders{registry: reg, store: store, now: func() time.Time { return now }}
	src := r.sources(hubstore.Repo{HubRepoID: "org/app"})

	clients, err := src.Clients.ReadClients(context.Background())
	if want := []string{"supervisor:s1", "worker:nostate", "worker:w1"}; err != nil || !reflect.DeepEqual(clients.Live, want) {
		t.Fatalf("ReadClients = %+v, %v, want live %v", clients, err, want)
	}
	stuck, err := src.StuckWork.ReadStuckWork(context.Background())
	if want := (releasesoak.StuckWorkReading{Stalled: 2, Exhausted: 1, Overdue: 1, OverdueAcceptance: 1}); err != nil || stuck != want {
		t.Fatalf("ReadStuckWork = %+v, %v, want %+v", stuck, err, want)
	}
	alerts, err := src.Alerts.ReadAlerts(context.Background())
	if want := []releasesoak.AlertReading{{ID: "d1", Title: "boom", Service: "lotan"}}; err != nil || !reflect.DeepEqual(alerts, want) {
		t.Fatalf("ReadAlerts = %+v, %v, want only the repository's active defects", alerts, err)
	}

	// The first read has no earlier board to compare with; a lease that
	// completed after the reader started counts, and so does a bead the
	// board shows closed since the previous read.
	drains, err := src.Drains.ReadDrains(context.Background())
	if err != nil || len(drains) != 1 || drains[0].Repo != "org/app" || drains[0].WorkableBeads != 3 || drains[0].LeasesCompleted != 1 || drains[0].BeadsClosed != 0 {
		t.Fatalf("first ReadDrains = %+v, %v", drains, err)
	}
	reg.states["w1"] = board(3, 7)
	drains, err = src.Drains.ReadDrains(context.Background())
	if err != nil || len(drains) != 1 || drains[0].BeadsClosed != 2 {
		t.Fatalf("second ReadDrains = %+v, %v, want 2 closed beads", drains, err)
	}
}
