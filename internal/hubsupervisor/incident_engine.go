package hubsupervisor

import (
	"context"
	"errors"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

// IncidentEngine adapts a late-bound WatcherCoordinator to the incident
// actions of the hub HTTP API (hubserver.IncidentBackend): the coordinator is
// built after the server, so it is read when a request arrives. Until it
// exists the actions answer an error and no runners are listed.
type IncidentEngine struct {
	Coordinator func() *WatcherCoordinator
}

var _ hubserver.IncidentBackend = IncidentEngine{}

// errNoIncidentEngine is returned while no coordinator is bound.
var errNoIncidentEngine = tagged(hubserver.ErrIncidentUnavailable, errors.New("hubsupervisor: the incident engine is not running"))

func (e IncidentEngine) coordinator() *WatcherCoordinator {
	if e.Coordinator == nil {
		return nil
	}
	return e.Coordinator()
}

// CheckRepo implements hubserver.IncidentBackend.
func (e IncidentEngine) CheckRepo(ctx context.Context, name string) (string, bool) {
	if c := e.coordinator(); c != nil {
		return c.CheckRepo(ctx, name)
	}
	return "", false
}

// RunCheck implements hubserver.IncidentBackend.
func (e IncidentEngine) RunCheck(ctx context.Context, name string) error {
	c := e.coordinator()
	if c == nil {
		return errNoIncidentEngine
	}
	return mapIncidentError(c.RunCheck(ctx, name))
}

// ResolveIncident implements hubserver.IncidentBackend.
func (e IncidentEngine) ResolveIncident(ctx context.Context, incidentID, actor, note string) (hubstore.Incident, error) {
	c := e.coordinator()
	if c == nil {
		return hubstore.Incident{}, errNoIncidentEngine
	}
	return c.ResolveIncident(ctx, incidentID, actor, note)
}

// SuppressIncident implements hubserver.IncidentBackend.
func (e IncidentEngine) SuppressIncident(ctx context.Context, incidentID, actor, note string) (hubstore.Incident, error) {
	c := e.coordinator()
	if c == nil {
		return hubstore.Incident{}, errNoIncidentEngine
	}
	inc, err := c.SuppressIncident(ctx, incidentID, actor, note)
	return inc, mapIncidentError(err)
}

// Remediate implements hubserver.IncidentBackend.
func (e IncidentEngine) Remediate(ctx context.Context, incidentID, actor string, params map[string]any) error {
	c := e.coordinator()
	if c == nil {
		return errNoIncidentEngine
	}
	return mapIncidentError(c.Remediate(ctx, incidentID, actor, params))
}

// Runners implements hubserver.IncidentBackend.
func (e IncidentEngine) Runners() []hubserver.IncidentRunner {
	c := e.coordinator()
	if c == nil {
		return nil
	}
	statuses := c.RunnerStatuses()
	out := make([]hubserver.IncidentRunner, 0, len(statuses))
	for _, r := range statuses {
		out = append(out, hubserver.IncidentRunner{
			ClientID: r.ClientID, Mode: r.Mode, RepoName: r.RepoName, Host: r.Host, Plugins: r.Plugins, Tags: r.Tags,
			MaxConcurrent: r.MaxConcurrent, ActiveJobs: r.ActiveJobs, HoldReason: r.HoldReason, ConnectedAt: r.ConnectedAt,
		})
	}
	return out
}

// mapIncidentError turns the coordinator's refusals into the sentinel errors
// the HTTP routes map to statuses, keeping the coordinator's text.
func mapIncidentError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrCheckInFlight):
		return tagged(hubserver.ErrIncidentCheckInFlight, err)
	case errors.Is(err, ErrWatcherDisabled):
		return tagged(hubserver.ErrIncidentUnavailable, err)
	case errors.Is(err, ErrIncidentResolved):
		return tagged(hubserver.ErrIncidentResolved, err)
	case errors.Is(err, ErrNoWatchRunner):
		return tagged(hubserver.ErrIncidentNoRunner, err)
	case errors.Is(err, ErrRemediationParams):
		return tagged(hubserver.ErrIncidentParams, err)
	case errors.Is(err, ErrRemediationUnavailable):
		return tagged(hubserver.ErrIncidentNotRemediable, err)
	case errors.Is(err, errTier1Busy), errors.Is(err, errTier1Circuit), errors.Is(err, errTier1Blocked):
		return tagged(hubserver.ErrIncidentRemediationHeld, err)
	}
	return err
}
