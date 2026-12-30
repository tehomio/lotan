package watcher

import (
	"context"
	"time"
)

// Result and payload size limits aligned with the WatchJob and WatchJobResult
// protobuf wire contract.
const (
	// MaxRequestBytes bounds WatchJob.spec_json and external plugin requests.
	MaxRequestBytes = 32 << 10
	// MaxSummaryBytes bounds scrubbed WatchJobResult.summary.
	MaxSummaryBytes = 512
	// MaxEvidenceBytes bounds scrubbed WatchJobResult.evidence_json and external
	// plugin responses.
	MaxEvidenceBytes = 64 << 10
)

// Status is the outcome status of a probe, silence check, or remediation step,
// aligned with WatchJobResult.status.
type Status string

const (
	StatusOK         Status = "ok"
	StatusDegraded   Status = "degraded"
	StatusFailing    Status = "failing"
	StatusSuppressed Status = "suppressed"
	StatusError      Status = "error"
	StatusTimeout    Status = "timeout"
	StatusRefused    Status = "refused"
)

// Severity is the incident severity level aligned with WatchJobResult.severity.
type Severity string

const (
	SeverityInfo Severity = "info"
	SeveritySev3 Severity = "sev3"
	SeveritySev2 Severity = "sev2"
	SeveritySev1 Severity = "sev1"
)

// Capability identifies a plugin capability exposed through the registry and
// external plugin wire protocol.
type Capability string

const (
	CapProbe       Capability = "probe"
	CapLogQuery    Capability = "log_query"
	CapMetricQuery Capability = "metric_query"
	CapChangeQuery Capability = "change_query"
	CapSilence     Capability = "silence"
	CapRemediate   Capability = "remediate"
	CapNotify      Capability = "notify"
)

// Plugin is the common identity interface implemented by every watcher plugin.
type Plugin interface {
	Name() string
}

// RunnerOnlyPlugin is optionally implemented by plugins that MUST only execute
// on a watcher runner or worker (never on lotan-server), such as external-exec
// and external-mcp.
type RunnerOnlyPlugin interface {
	RunnerOnly() bool
}

// IsRunnerOnly reports whether plugin is restricted to runner/worker execution.
func IsRunnerOnly(plugin any) bool {
	ro, ok := plugin.(RunnerOnlyPlugin)
	return ok && ro.RunnerOnly()
}

// IsRunnerOnlyKind reports whether a configured plugin kind is restricted to
// runner/worker execution and must be rejected on lotan-server at startup.
func IsRunnerOnlyKind(kind string) bool {
	switch kind {
	case "external-exec", "external-mcp":
		return true
	default:
		return false
	}
}

// ProbeRequest is the input to a ProbePlugin.
type ProbeRequest struct {
	Target   string
	Endpoint string
	Params   map[string]any
	Secrets  SecretResolver
}

// ProbeResult is the bounded, scrubbed outcome of a ProbePlugin.
type ProbeResult struct {
	Status          Status         `json:"status"`
	Severity        Severity       `json:"severity,omitempty"`
	Summary         string         `json:"summary"`
	FingerprintHint string         `json:"fingerprint_hint,omitempty"`
	Evidence        map[string]any `json:"evidence,omitempty"`
	EvidenceJSON    string         `json:"evidence_json,omitempty"`
	Truncated       bool           `json:"truncated,omitempty"`
	Duration        time.Duration  `json:"-"`
}

// ProbePlugin evaluates health or forecast conditions against a target.
type ProbePlugin interface {
	Plugin
	Probe(ctx context.Context, req ProbeRequest) (ProbeResult, error)
}

// LogQueryRequest is the input to a LogQueryPlugin.
type LogQueryRequest struct {
	Endpoint string
	Query    string
	Start    time.Time
	End      time.Time
	Limit    int
	MaxBytes int
	Params   map[string]any
	Secrets  SecretResolver
}

// LogEntry is one scrubbed log line returned by a LogQueryPlugin.
type LogEntry struct {
	Timestamp time.Time         `json:"timestamp,omitempty"`
	Line      string            `json:"line"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// LogQueryResult is the bounded, scrubbed outcome of a LogQueryPlugin.
type LogQueryResult struct {
	Entries      []LogEntry `json:"entries"`
	Summary      string     `json:"summary"`
	EvidenceJSON string     `json:"evidence_json,omitempty"`
	Truncated    bool       `json:"truncated,omitempty"`
}

// LogQueryPlugin retrieves bounded forensic log lines for diagnosis.
type LogQueryPlugin interface {
	Plugin
	QueryLogs(ctx context.Context, req LogQueryRequest) (LogQueryResult, error)
}

// MetricQueryRequest is the input to a MetricQueryPlugin.
type MetricQueryRequest struct {
	Endpoint string
	Query    string
	Time     time.Time
	Params   map[string]any
	Secrets  SecretResolver
}

// MetricSample is one instant metric sample returned by a MetricQueryPlugin.
type MetricSample struct {
	Labels    map[string]string `json:"labels,omitempty"`
	Value     float64           `json:"value"`
	Timestamp time.Time         `json:"timestamp,omitempty"`
}

// MetricQueryResult is the bounded, scrubbed outcome of a MetricQueryPlugin.
type MetricQueryResult struct {
	Samples      []MetricSample `json:"samples"`
	Summary      string         `json:"summary"`
	EvidenceJSON string         `json:"evidence_json,omitempty"`
	Truncated    bool           `json:"truncated,omitempty"`
}

// MetricQueryPlugin executes instant metric queries for diagnosis or checks.
type MetricQueryPlugin interface {
	Plugin
	QueryMetrics(ctx context.Context, req MetricQueryRequest) (MetricQueryResult, error)
}

// SilenceQueryRequest is the input to a SilencePlugin.
type SilenceQueryRequest struct {
	Endpoint  string
	Labels    map[string]string
	TagPrefix string
	Params    map[string]any
	Secrets   SecretResolver
}

// SilenceMatch describes an active silence that matched a check or incident.
type SilenceMatch struct {
	ID        string            `json:"id"`
	Comment   string            `json:"comment"`
	CreatedBy string            `json:"created_by,omitempty"`
	StartsAt  time.Time         `json:"starts_at,omitempty"`
	EndsAt    time.Time         `json:"ends_at,omitempty"`
	Matchers  map[string]string `json:"matchers,omitempty"`
}

// SilenceResult is the bounded, scrubbed outcome of a SilencePlugin.
type SilenceResult struct {
	Silenced     bool           `json:"silenced"`
	Reason       string         `json:"reason,omitempty"`
	Matches      []SilenceMatch `json:"matches,omitempty"`
	Summary      string         `json:"summary"`
	EvidenceJSON string         `json:"evidence_json,omitempty"`
	Truncated    bool           `json:"truncated,omitempty"`
}

// SilencePlugin checks whether an active maintenance silence suppresses an
// incident, patrol check, or remediation.
type SilencePlugin interface {
	Plugin
	CheckSilence(ctx context.Context, req SilenceQueryRequest) (SilenceResult, error)
}

// ChangeQueryRequest is the input to a ChangeProvider.
type ChangeQueryRequest struct {
	Endpoint   string
	Since      time.Time
	Until      time.Time
	Namespaces []string
	Service    string
	Params     map[string]any
	Secrets    SecretResolver
}

// ChangeRecord describes one recent infrastructure or secret change correlated
// with an incident.
type ChangeRecord struct {
	Kind      string            `json:"kind"`
	Namespace string            `json:"namespace,omitempty"`
	Name      string            `json:"name"`
	Revision  string            `json:"revision,omitempty"`
	Summary   string            `json:"summary"`
	Timestamp time.Time         `json:"timestamp"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// ChangeQueryResult is the bounded, scrubbed outcome of a ChangeProvider.
type ChangeQueryResult struct {
	Changes      []ChangeRecord `json:"changes"`
	Summary      string         `json:"summary"`
	EvidenceJSON string         `json:"evidence_json,omitempty"`
	Truncated    bool           `json:"truncated,omitempty"`
}

// ChangeProvider queries recent deployment, reconciliation, or secret-rotation
// transitions for automatic Tier 0 incident correlation.
type ChangeProvider interface {
	Plugin
	QueryChanges(ctx context.Context, req ChangeQueryRequest) (ChangeQueryResult, error)
}

// RemediationRequest is the input to a RemediationPlugin phase.
type RemediationRequest struct {
	Action        string
	Target        string
	IncidentID    string
	ApprovalID    string
	FixedParams   map[string]any
	Params        map[string]any
	AllowedParams ParamSchema
	Secrets       SecretResolver
}

// RemediationStepResult is the bounded, scrubbed outcome of PreCheck, Execute,
// or PostVerify.
type RemediationStepResult struct {
	Passed       bool           `json:"passed"`
	Status       Status         `json:"status"`
	Summary      string         `json:"summary"`
	Evidence     map[string]any `json:"evidence,omitempty"`
	EvidenceJSON string         `json:"evidence_json,omitempty"`
	Truncated    bool           `json:"truncated,omitempty"`
}

// RemediationPlugin implements a bounded, idempotent Tier 1 remediation with
// mandatory PreCheck, Execute, and PostVerify phases.
type RemediationPlugin interface {
	Plugin
	PreCheck(ctx context.Context, req RemediationRequest) (RemediationStepResult, error)
	Execute(ctx context.Context, req RemediationRequest) (RemediationStepResult, error)
	PostVerify(ctx context.Context, req RemediationRequest) (RemediationStepResult, error)
}

// NotificationEvent is the normalized payload delivered by a NotifierPlugin.
type NotificationEvent struct {
	EventKind  string            `json:"event_kind"`
	Severity   Severity          `json:"severity"`
	Repo       string            `json:"repo,omitempty"`
	IncidentID string            `json:"incident_id,omitempty"`
	ApprovalID string            `json:"approval_id,omitempty"`
	Service    string            `json:"service,omitempty"`
	Title      string            `json:"title"`
	Summary    string            `json:"summary"`
	RunbookRef string            `json:"runbook_ref,omitempty"`
	DedupKey   string            `json:"dedup_key,omitempty"`
	URL        string            `json:"url,omitempty"`
	Fields     map[string]string `json:"fields,omitempty"`
	OccurredAt time.Time         `json:"occurred_at,omitempty"`
}

// NotifyRequest is the input to a NotifierPlugin.
type NotifyRequest struct {
	Event   NotificationEvent
	Params  map[string]any
	Secrets SecretResolver
}

// NotifyResult is the bounded, scrubbed outcome of a NotifierPlugin.
type NotifyResult struct {
	Delivered    bool   `json:"delivered"`
	StatusCode   int    `json:"status_code,omitempty"`
	Summary      string `json:"summary"`
	EvidenceJSON string `json:"evidence_json,omitempty"`
	Truncated    bool   `json:"truncated,omitempty"`
}

// NotifierPlugin delivers outbound incident, approval, escalation, and
// postmortem notifications.
type NotifierPlugin interface {
	Plugin
	Notify(ctx context.Context, req NotifyRequest) (NotifyResult, error)
}
