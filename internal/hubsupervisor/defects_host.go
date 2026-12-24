package hubsupervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/defects"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// The Host's side of the escaped-defect flow: defect webhook ingest, the push
// alert bridge, the storm resume, and the deploy-regression hand-off. The
// flow itself (supervisorflows.DefectsFlow) is registered like any other and
// ticked by Run.

var errDefectsNotHosted = errors.New("hubsupervisor: the defects flow is not hosted")

// regressionTimeout bounds telling the defects flow of a failed deploy once
// the runtime changed, after the caller's context may be gone.
const regressionTimeout = 30 * time.Second

// defectsFlow returns the registered DefectsFlow.
func (h *Host) defectsFlow() (*supervisorflows.DefectsFlow, error) {
	if h.o.Defects == nil {
		return nil, errDefectsNotHosted
	}
	f, ok := h.reg.Get(supervisorflows.DefectsFlowName)
	if !ok {
		return nil, errors.New("hubsupervisor: defects flow is not registered")
	}
	df, ok := f.(*supervisorflows.DefectsFlow)
	if !ok {
		return nil, errors.New("hubsupervisor: registered defects flow is not *supervisorflows.DefectsFlow")
	}
	return df, nil
}

// defectsManaged reports whether the defects flow is hosted here, which makes
// every repository defect-managed.
func (h *Host) defectsManaged() bool {
	if h.o.Defects == nil {
		return false
	}
	_, ok := h.reg.Get(supervisorflows.DefectsFlowName)
	return ok
}

func (h *Host) defectsEnv() supervisorflows.Env {
	return supervisorflows.Env{
		Config: h.o.Config, Now: h.o.Now(), Trigger: supervisorflows.TriggerExplicit,
		Forge: h.o.Forge, Guardrails: h.o.Guardrails, Relay: h.o.Relay,
		Logf: func(format string, args ...any) {
			h.o.Log.Info(fmt.Sprintf(format, args...), "flow", supervisorflows.DefectsFlowName)
		},
	}
}

// IngestDefectEvent records one sanitized event of the defect webhook source
// into DefectsFlow (the source's target repository), normalizes the wakes the
// breakers raise with DefectsFlowName and routes them.
func (h *Host) IngestDefectEvent(ctx context.Context, source string, ev defects.Event) (supervisorflows.DefectsIngestResult, error) {
	if h.o.Defects == nil {
		return supervisorflows.DefectsIngestResult{}, errDefectsNotHosted
	}
	t, err := h.o.Defects.SourceTarget(ctx, source)
	if err != nil {
		return supervisorflows.DefectsIngestResult{}, err
	}
	return h.ingestDefect(ctx, t, ev)
}

func (h *Host) ingestDefect(ctx context.Context, t supervisorflows.DefectsTarget, ev defects.Event) (supervisorflows.DefectsIngestResult, error) {
	df, err := h.defectsFlow()
	if err != nil {
		return supervisorflows.DefectsIngestResult{}, err
	}
	res, err := df.IngestEvent(ctx, h.defectsEnv(), t, ev)
	h.routeDefectWakes(ctx, res.Wakes)
	return res, err
}

func (h *Host) routeDefectWakes(ctx context.Context, wakes []supervisorflows.WakeException) {
	now := h.o.Now()
	for i := range wakes {
		wakes[i] = wakes[i].Normalize(supervisorflows.DefectsFlowName, now)
	}
	h.route(ctx, wakes)
}

// IngestDefectEvents records the events of one defect webhook delivery and
// summarizes them for the HTTP response. A failing event does not stop the
// rest; the errors are joined.
func (h *Host) IngestDefectEvents(ctx context.Context, source string, events []defects.Event) (hubserver.DefectIngestSummary, error) {
	if h.o.Defects == nil {
		return hubserver.DefectIngestSummary{}, errDefectsNotHosted
	}
	t, err := h.o.Defects.SourceTarget(ctx, source)
	if err != nil {
		return hubserver.DefectIngestSummary{}, err
	}
	sum := hubserver.DefectIngestSummary{HubRepoID: t.RepoID}
	var errs []error
	for _, ev := range events {
		res, err := h.ingestDefect(ctx, t, ev)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		sum.Wakes += len(res.Wakes)
		sum.Items = append(sum.Items, hubserver.DefectIngestItem{
			DefectID: res.DefectID, Fingerprint: res.Fingerprint, Status: res.Status, BeadID: res.BeadID, Correlated: res.Correlated,
		})
	}
	return sum, errors.Join(errs...)
}

// ingestAlertDefects is IngestAlertWebhook for a defect-managed repository:
// each message is normalized by the Alertmanager mapper and recorded by
// DefectsFlow, after the open alert-fp:<key> bead AlertsFlow would have
// matched (if any) is adopted, so no duplicate bead is ever filed.
func (h *Host) ingestAlertDefects(ctx context.Context, source string, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error) {
	res := supervisorflows.AlertsIngestResult{Received: len(msgs)}
	if h.o.Webhooks == nil {
		return res, errors.New("hubsupervisor: alert webhooks are not configured")
	}
	src, ok := h.o.Webhooks.Source(source)
	if !ok {
		return res, fmt.Errorf("hubsupervisor: unknown alert webhook %q", source)
	}
	// A resolved alert in the batch closes its escalations before the
	// batch's wakes go out (see Host.run): a wake merged into a card the
	// clear then closed would be lost.
	for _, m := range msgs {
		if _, ok := supervisorflows.AlertRoute(src, m); !ok {
			continue
		}
		if c, ok := supervisorflows.AlertResolvedCause(source, m); ok && !slices.Contains(res.Cleared, c) {
			res.Cleared = append(res.Cleared, c)
		}
	}
	slices.Sort(res.Cleared)
	h.o.Stale.PruneCleared(ctx, res.Cleared)
	var errs []error
	for _, m := range msgs {
		repoRef, ok := supervisorflows.AlertRoute(src, m)
		if !ok {
			res.Processed++ // filtered, as AlertsFlow counts it
			continue
		}
		t, err := h.o.Defects.RepoTarget(ctx, repoRef)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// The defects flow files and drains the defect; a sev1 alert (a
		// critical one, a failing disk, a lost backup) still goes to the
		// operator, and its resolve closes that card, as with AlertsFlow.
		if w, ok := supervisorflows.AlertSev1Wake(source, m, t.RepoID); ok {
			w = w.Normalize(supervisorflows.AlertsFlowName, h.o.Now())
			h.route(ctx, []supervisorflows.WakeException{w})
			res.Wakes = append(res.Wakes, w)
		}
		events, err := alertEvents(source, m, h.o.Now())
		if err != nil {
			errs = append(errs, fmt.Errorf("alert %s: %w", m.ID, err))
			continue
		}
		for _, ev := range events {
			if ev.State == defects.StateFiring {
				if _, err := h.o.Defects.AdoptAlertBead(ctx, t.RepoID, source, m, ev.Fingerprint); err != nil {
					h.o.Log.Warn("defects: matching an open alert bead failed", "source", source, "err", err)
				}
			}
			out, err := h.ingestDefect(ctx, t, ev)
			res.Wakes = append(res.Wakes, out.Wakes...)
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		res.Processed++
	}
	return res, errors.Join(errs...)
}

// defectsTarget resolves hubRepoID's target and the hosted flow.
func (h *Host) defectsTarget(ctx context.Context, hubRepoID string) (supervisorflows.DefectsTarget, *supervisorflows.DefectsFlow, error) {
	df, err := h.defectsFlow()
	if err != nil {
		return supervisorflows.DefectsTarget{}, nil, err
	}
	t, err := h.o.Defects.RepoTarget(ctx, hubRepoID)
	return t, df, err
}

// DefectsStatus implements hubserver.DefectsBackend: hubRepoID's breaker
// state.
func (h *Host) DefectsStatus(ctx context.Context, hubRepoID string) (hubserver.DefectsStatus, error) {
	t, df, err := h.defectsTarget(ctx, hubRepoID)
	if err != nil {
		return hubserver.DefectsStatus{}, err
	}
	st, err := df.Status(ctx, h.defectsEnv(), t)
	if err != nil {
		return hubserver.DefectsStatus{}, err
	}
	return hubserver.DefectsStatus{
		StormPaused: st.StormPaused, StormPausedAt: st.StormPausedAt, Halted: st.Halted, HaltReason: st.HaltReason,
		AutoDrains: st.AutoDrains, MaxOpenDefects: t.Policy.MaxOpenDefectsPerRepo,
	}, nil
}

// ResumeDefects clears hubRepoID's storm pause and failed-rollback halt.
func (h *Host) ResumeDefects(ctx context.Context, hubRepoID string) error {
	t, df, err := h.defectsTarget(ctx, hubRepoID)
	if err != nil {
		return err
	}
	return df.Resume(ctx, h.defectsEnv(), t)
}

// DeployRegression hands a failed post-deploy verification (or a rollback of
// soak) to DefectsFlow: it files the forward-fix defect through the flow's
// breakers. A rollback that did not leave a verified runtime also halts the
// repository's autonomous defect actions and escalates, with the holds left
// set. Lotan never reverts main.
func (h *Host) DeployRegression(ctx context.Context, hubRepoID string, soak hubstore.DeploySoak, reason string) error {
	t, df, err := h.defectsTarget(ctx, hubRepoID)
	if err != nil {
		return err
	}
	env := h.defectsEnv()
	if soak.Status == string(defects.SoakRollbackFailed) {
		if err := df.Halt(ctx, env, t, "rollback of "+soak.SoakID+" failed"); err != nil {
			return err
		}
		h.EmitWake(ctx, supervisorflows.WakeException{
			Kind: defects.WakeRollbackFailed, Severity: supervisorflows.WakeEscalate, Flow: supervisorflows.DefectsFlowName,
			Repo: hubRepoID, Target: soak.SoakID,
			Summary: "Rollback of deploy " + shortSHA(soak.DeploySHA) + " failed; holds stay set and autonomous defect actions are halted",
			Facts: map[string]any{
				"soak_id": soak.SoakID, "deploy_sha": soak.DeploySHA, "previous_sha": soak.PreviousSHA,
				"adapter": soak.Adapter, "client": t.ClientID,
				// No verified runtime is left: production is at risk.
				supervisorflows.FactAtRisk: []string{supervisorflows.AtRiskProduction},
				supervisorflows.FactImpact: "the rollback of deploy " + shortSHA(soak.DeploySHA) + " did not leave a verified runtime; production may be down until a person acts",
			},
		})
	}
	ev, err := deployRegressionEvent(soak, reason, h.o.Now())
	if err != nil {
		return err
	}
	_, err = h.ingestDefect(ctx, t, ev)
	return err
}

func shortSHA(sha string) string {
	if sha == "" {
		return "(unknown)"
	}
	return sha[:min(len(sha), 12)]
}

// deployRegressionEvent is the defect event of a deploy whose smoke check
// failed: one stable fingerprint per adapter, so repeats of the same
// regression collapse onto one defect. The event id, though, is unique per
// report: one soak is legitimately reported more than once (a failed
// auto-rollback, then the operator's rollback), and a reused id would trip
// hub_defect_events.event_id UNIQUE. The delivery id therefore carries the
// soak's status at report time, the reason and the report time on top of the
// soak id.
func deployRegressionEvent(soak hubstore.DeploySoak, reason string, now time.Time) (defects.Event, error) {
	body, err := json.Marshal(map[string]any{
		"source_kind": string(defects.SourceGeneric), "service": soak.Adapter, "severity": string(defects.SeverityP1),
		"state": string(defects.StateFiring), "title": "Deploy regression at " + shortSHA(soak.DeploySHA) + ": post-deploy verification failed",
		"error_class": "deploy-verify-failed", "deploy_sha": soak.DeploySHA, "occurred_at": now.UTC().Format(time.RFC3339),
		"message": reason,
	})
	if err != nil {
		return defects.Event{}, err
	}
	events, err := defects.NormalizeWebhook(defects.SourceGeneric, body, defects.NormalizeOptions{
		Source: "lotan-deploy", DeliveryID: deployRegressionDeliveryID(soak, reason, now), Now: now,
	})
	if err != nil {
		return defects.Event{}, fmt.Errorf("deploy regression event: %w", err)
	}
	if len(events) != 1 {
		return defects.Event{}, fmt.Errorf("deploy regression event: normalized to %d events, want 1", len(events))
	}
	return events[0], nil
}

// deployRegressionDeliveryID discriminates the reports of one soak: its status
// (an operator rollback after a failed auto-rollback differs even within the
// same instant), the reason and the report time.
func deployRegressionDeliveryID(soak hubstore.DeploySoak, reason string, now time.Time) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{soak.SoakID, soak.Status, reason, now.UTC().Format(time.RFC3339Nano)}, "\x00")))
	return soak.SoakID + "@" + hex.EncodeToString(sum[:8])
}

// hostDefectsBackend is the hubserver.DefectsBackend over a (late-bound) Host.
type hostDefectsBackend struct{ host func() *Host }

var _ hubserver.DefectsBackend = hostDefectsBackend{}

// NewDefectsBackend adapts the late-bound host to the hubserver.DefectsBackend
// behind the defect, soak, retro, resume and rollback routes.
func NewDefectsBackend(host func() *Host) hubserver.DefectsBackend { return hostDefectsBackend{host} }

var errNoDefectsHost = errors.New("hubsupervisor: supervisor host is not initialized")

// Status implements hubserver.DefectsBackend.
func (b hostDefectsBackend) Status(ctx context.Context, hubRepoID string) (hubserver.DefectsStatus, error) {
	h := b.host()
	if h == nil {
		return hubserver.DefectsStatus{}, errNoDefectsHost
	}
	return h.DefectsStatus(ctx, hubRepoID)
}

// Resume implements hubserver.DefectsBackend.
func (b hostDefectsBackend) Resume(ctx context.Context, hubRepoID string) error {
	h := b.host()
	if h == nil {
		return errNoDefectsHost
	}
	return h.ResumeDefects(ctx, hubRepoID)
}

// DeployRegression implements hubserver.DefectsBackend.
func (b hostDefectsBackend) DeployRegression(ctx context.Context, hubRepoID string, soak hubstore.DeploySoak, reason string) error {
	h := b.host()
	if h == nil {
		return errNoDefectsHost
	}
	return h.DeployRegression(ctx, hubRepoID, soak, reason)
}
