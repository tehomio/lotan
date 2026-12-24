package releasesoak_test

import (
	"context"
	"time"

	"github.com/tehomio/lotan/internal/releasesoak"
)

type fakeSources struct {
	health    releasesoak.HealthReading
	healthErr error

	proc    releasesoak.ProcessReading
	procErr error

	logRate    float64
	logRateErr error

	clients    releasesoak.ClientsReading
	clientsErr error

	drains    []releasesoak.RepoDrainReading
	drainsErr error

	stuck    releasesoak.StuckWorkReading
	stuckErr error

	alerts    []releasesoak.AlertReading
	alertsErr error

	probes    []releasesoak.ProbeReading
	probesErr error
	useProbes bool
}

func newHealthyFakeSources(bootAt time.Time) *fakeSources {
	return &fakeSources{
		health: releasesoak.HealthReading{Healthy: true, Detail: "ok"},
		proc:   releasesoak.ProcessReading{BootID: "boot-1", StartedAt: bootAt},
		clients: releasesoak.ClientsReading{
			Live: []string{"worker-1", "supervisor-1"},
		},
		drains: []releasesoak.RepoDrainReading{
			{Repo: "tehomio/lotan", WorkableBeads: 2, BeadsClosed: 1},
		},
	}
}

func (f *fakeSources) Sources() releasesoak.Sources {
	s := releasesoak.Sources{
		Health:    f,
		Restarts:  f,
		LogRate:   f,
		Clients:   f,
		Drains:    f,
		StuckWork: f,
		Alerts:    f,
	}
	if f.useProbes {
		s.Probes = f
	}
	return s
}

func (f *fakeSources) CheckHealth(_ context.Context) (releasesoak.HealthReading, error) {
	return f.health, f.healthErr
}

func (f *fakeSources) ReadProcess(_ context.Context) (releasesoak.ProcessReading, error) {
	return f.proc, f.procErr
}

func (f *fakeSources) ReadLogRate(_ context.Context, _ time.Duration) (float64, error) {
	return f.logRate, f.logRateErr
}

func (f *fakeSources) ReadClients(_ context.Context) (releasesoak.ClientsReading, error) {
	return f.clients, f.clientsErr
}

func (f *fakeSources) ReadDrains(_ context.Context) ([]releasesoak.RepoDrainReading, error) {
	return f.drains, f.drainsErr
}

func (f *fakeSources) ReadStuckWork(_ context.Context) (releasesoak.StuckWorkReading, error) {
	return f.stuck, f.stuckErr
}

func (f *fakeSources) ReadAlerts(_ context.Context) ([]releasesoak.AlertReading, error) {
	return f.alerts, f.alertsErr
}

func (f *fakeSources) RunProbes(_ context.Context) ([]releasesoak.ProbeReading, error) {
	return f.probes, f.probesErr
}
