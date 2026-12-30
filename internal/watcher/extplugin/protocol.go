package extplugin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/tehomio/lotan/internal/watcher"
)

// External plugin JSON wire schema identifiers.
const (
	RequestSchema  = "lotan.watcher.plugin.req/v1"
	ResponseSchema = "lotan.watcher.plugin.resp/v1"
)

// External plugin capability path segments.
const (
	CapProbe               = "probe"
	CapLogQuery            = "log_query"
	CapMetricQuery         = "metric_query"
	CapChangeQuery         = "change_query"
	CapSilence             = "silence"
	CapRemediatePreCheck   = "remediate_precheck"
	CapRemediateExecute    = "remediate_execute"
	CapRemediatePostVerify = "remediate_postverify"
	CapNotify              = "notify"
)

// PluginRequest is the lotan.watcher.plugin.req/v1 wire envelope (<= 32 KiB).
type PluginRequest struct {
	Schema     string                     `json:"schema"`
	Capability string                     `json:"capability"`
	Target     string                     `json:"target,omitempty"`
	Action     string                     `json:"action,omitempty"`
	IncidentID string                     `json:"incident_id,omitempty"`
	ApprovalID string                     `json:"approval_id,omitempty"`
	Query      string                     `json:"query,omitempty"`
	Since      string                     `json:"since,omitempty"`
	Until      string                     `json:"until,omitempty"`
	Limit      int                        `json:"limit,omitempty"`
	TagPrefix  string                     `json:"tag_prefix,omitempty"`
	Labels     map[string]string          `json:"labels,omitempty"`
	Namespaces []string                   `json:"namespaces,omitempty"`
	Params     map[string]any             `json:"params,omitempty"`
	Event      *watcher.NotificationEvent `json:"event,omitempty"`
}

// PluginResponse is the lotan.watcher.plugin.resp/v1 wire envelope (<= 64 KiB),
// decoded with DisallowUnknownFields.
type PluginResponse struct {
	Schema          string                 `json:"schema"`
	Status          watcher.Status         `json:"status,omitempty"`
	Severity        watcher.Severity       `json:"severity,omitempty"`
	Summary         string                 `json:"summary,omitempty"`
	FingerprintHint string                 `json:"fingerprint_hint,omitempty"`
	Passed          bool                   `json:"passed,omitempty"`
	Silenced        bool                   `json:"silenced,omitempty"`
	SilenceReason   string                 `json:"silence_reason,omitempty"`
	Delivered       bool                   `json:"delivered,omitempty"`
	Evidence        map[string]any         `json:"evidence,omitempty"`
	Entries         []watcher.LogEntry     `json:"entries,omitempty"`
	Samples         []watcher.MetricSample `json:"samples,omitempty"`
	Changes         []watcher.ChangeRecord `json:"changes,omitempty"`
	Matches         []watcher.SilenceMatch `json:"matches,omitempty"`
	Truncated       bool                   `json:"truncated,omitempty"`
	Error           string                 `json:"error,omitempty"`
}

func encodeRequest(req PluginRequest) ([]byte, error) {
	req.Schema = RequestSchema
	b, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("extplugin: marshal request: %w", err)
	}
	if len(b) > watcher.MaxRequestBytes {
		return nil, fmt.Errorf("extplugin: request exceeds %d bytes (%d bytes)", watcher.MaxRequestBytes, len(b))
	}
	return b, nil
}

func decodeResponse(raw []byte) (PluginResponse, error) {
	if len(raw) > watcher.MaxEvidenceBytes {
		return PluginResponse{}, fmt.Errorf("extplugin: response exceeds %d bytes", watcher.MaxEvidenceBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var resp PluginResponse
	if err := dec.Decode(&resp); err != nil {
		return PluginResponse{}, fmt.Errorf("extplugin: decode response: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return PluginResponse{}, errors.New("extplugin: unexpected trailing data in response")
	}
	if resp.Schema != ResponseSchema {
		return PluginResponse{}, fmt.Errorf("extplugin: unexpected response schema %q (want %q)", resp.Schema, ResponseSchema)
	}
	return resp, nil
}

func toProbeResult(resp PluginResponse, dur time.Duration, secrets []string) (watcher.ProbeResult, error) {
	if resp.Error != "" {
		return watcher.ProbeResult{}, errors.New(watcher.ScrubSummary(resp.Error, secrets...))
	}
	st := resp.Status
	if st == "" {
		st = watcher.StatusOK
	}
	ev, trunc := watcher.ScrubEvidence(resp.Evidence, secrets...)
	return watcher.ProbeResult{
		Status:          st,
		Severity:        resp.Severity,
		Summary:         watcher.ScrubSummary(resp.Summary, secrets...),
		FingerprintHint: watcher.ScrubSummary(resp.FingerprintHint, secrets...),
		EvidenceJSON:    ev,
		Truncated:       resp.Truncated || trunc,
		Duration:        dur,
	}, nil
}

func toLogQueryResult(resp PluginResponse, secrets []string) (watcher.LogQueryResult, error) {
	if resp.Error != "" {
		return watcher.LogQueryResult{}, errors.New(watcher.ScrubSummary(resp.Error, secrets...))
	}
	entries := make([]watcher.LogEntry, len(resp.Entries))
	for i, e := range resp.Entries {
		entries[i] = watcher.LogEntry{
			Timestamp: e.Timestamp,
			Line:      watcher.ScrubText(e.Line, secrets...),
			Labels:    e.Labels,
		}
	}
	evObj := resp.Evidence
	if evObj == nil {
		evObj = map[string]any{"entries": entries}
	}
	ev, trunc := watcher.ScrubEvidence(evObj, secrets...)
	return watcher.LogQueryResult{
		Entries:      entries,
		Summary:      watcher.ScrubSummary(resp.Summary, secrets...),
		EvidenceJSON: ev,
		Truncated:    resp.Truncated || trunc,
	}, nil
}

func toMetricQueryResult(resp PluginResponse, secrets []string) (watcher.MetricQueryResult, error) {
	if resp.Error != "" {
		return watcher.MetricQueryResult{}, errors.New(watcher.ScrubSummary(resp.Error, secrets...))
	}
	evObj := resp.Evidence
	if evObj == nil {
		evObj = map[string]any{"samples": resp.Samples}
	}
	ev, trunc := watcher.ScrubEvidence(evObj, secrets...)
	return watcher.MetricQueryResult{
		Samples:      resp.Samples,
		Summary:      watcher.ScrubSummary(resp.Summary, secrets...),
		EvidenceJSON: ev,
		Truncated:    resp.Truncated || trunc,
	}, nil
}

func toChangeQueryResult(resp PluginResponse, secrets []string) (watcher.ChangeQueryResult, error) {
	if resp.Error != "" {
		return watcher.ChangeQueryResult{}, errors.New(watcher.ScrubSummary(resp.Error, secrets...))
	}
	changes := make([]watcher.ChangeRecord, len(resp.Changes))
	for i, c := range resp.Changes {
		changes[i] = watcher.ChangeRecord{
			Kind:      watcher.ScrubText(c.Kind, secrets...),
			Namespace: watcher.ScrubText(c.Namespace, secrets...),
			Name:      watcher.ScrubText(c.Name, secrets...),
			Revision:  watcher.ScrubText(c.Revision, secrets...),
			Summary:   watcher.ScrubSummary(c.Summary, secrets...),
			Timestamp: c.Timestamp,
			Metadata:  c.Metadata,
		}
	}
	evObj := resp.Evidence
	if evObj == nil {
		evObj = map[string]any{"changes": changes}
	}
	ev, trunc := watcher.ScrubEvidence(evObj, secrets...)
	return watcher.ChangeQueryResult{
		Changes:      changes,
		Summary:      watcher.ScrubSummary(resp.Summary, secrets...),
		EvidenceJSON: ev,
		Truncated:    resp.Truncated || trunc,
	}, nil
}

func toSilenceResult(resp PluginResponse, secrets []string) (watcher.SilenceResult, error) {
	if resp.Error != "" {
		return watcher.SilenceResult{}, errors.New(watcher.ScrubSummary(resp.Error, secrets...))
	}
	matches := make([]watcher.SilenceMatch, len(resp.Matches))
	for i, m := range resp.Matches {
		matches[i] = watcher.SilenceMatch{
			ID:        m.ID,
			Comment:   watcher.ScrubText(m.Comment, secrets...),
			CreatedBy: watcher.ScrubText(m.CreatedBy, secrets...),
			StartsAt:  m.StartsAt,
			EndsAt:    m.EndsAt,
			Matchers:  m.Matchers,
		}
	}
	evObj := resp.Evidence
	if evObj == nil {
		evObj = map[string]any{"silenced": resp.Silenced, "matches": matches}
	}
	ev, trunc := watcher.ScrubEvidence(evObj, secrets...)
	return watcher.SilenceResult{
		Silenced:     resp.Silenced,
		Reason:       watcher.ScrubSummary(resp.SilenceReason, secrets...),
		Matches:      matches,
		Summary:      watcher.ScrubSummary(resp.Summary, secrets...),
		EvidenceJSON: ev,
		Truncated:    resp.Truncated || trunc,
	}, nil
}

func toRemediationStepResult(resp PluginResponse, secrets []string) (watcher.RemediationStepResult, error) {
	if resp.Error != "" {
		return watcher.RemediationStepResult{
			Passed:  false,
			Status:  watcher.StatusError,
			Summary: watcher.ScrubSummary(resp.Error, secrets...),
		}, errors.New(watcher.ScrubSummary(resp.Error, secrets...))
	}
	st := resp.Status
	if st == "" {
		if resp.Passed {
			st = watcher.StatusOK
		} else {
			st = watcher.StatusFailing
		}
	}
	ev, trunc := watcher.ScrubEvidence(resp.Evidence, secrets...)
	return watcher.RemediationStepResult{
		Passed:       resp.Passed,
		Status:       st,
		Summary:      watcher.ScrubSummary(resp.Summary, secrets...),
		EvidenceJSON: ev,
		Truncated:    resp.Truncated || trunc,
	}, nil
}

func toNotifyResult(resp PluginResponse, statusCode int, secrets []string) (watcher.NotifyResult, error) {
	if resp.Error != "" {
		return watcher.NotifyResult{
			Delivered:  false,
			StatusCode: statusCode,
			Summary:    watcher.ScrubSummary(resp.Error, secrets...),
		}, errors.New(watcher.ScrubSummary(resp.Error, secrets...))
	}
	ev, trunc := watcher.ScrubEvidence(resp.Evidence, secrets...)
	return watcher.NotifyResult{
		Delivered:    resp.Delivered,
		StatusCode:   statusCode,
		Summary:      watcher.ScrubSummary(resp.Summary, secrets...),
		EvidenceJSON: ev,
		Truncated:    resp.Truncated || trunc,
	}, nil
}
