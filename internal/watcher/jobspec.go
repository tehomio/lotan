package watcher

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// JobSpecSchema is the schema of WatchJob.spec_json.
const JobSpecSchema = "lotan.watcher.job/v1"

// Watch job kinds (WatchJob.kind).
const (
	JobKindProbe        = "probe"
	JobKindLogQuery     = "log_query"
	JobKindMetricQuery  = "metric_query"
	JobKindChangeQuery  = "change_query"
	JobKindSilenceCheck = "silence_check"
	JobKindRemediate    = "remediate"
)

// JobSpec is the decoded WatchJob.spec_json the hub sends a runner: the
// trusted, allowlisted inputs of one job. It carries secret_ref names only,
// never secret values; the runner resolves them locally.
type JobSpec struct {
	Schema string `json:"schema"`
	// Check is the configured patrol check the job runs for (probes,
	// diagnosis queries); empty for remediations and change queries.
	Check   string `json:"check,omitempty"`
	Service string `json:"service,omitempty"`
	// Provider names the [watcher.providers.<name>] entry whose endpoint and
	// secret_ref the job uses.
	Provider  string         `json:"provider,omitempty"`
	Endpoint  string         `json:"endpoint,omitempty"`
	SecretRef string         `json:"secret_ref,omitempty"`
	Params    map[string]any `json:"params,omitempty"`
	// Query is the log or metric query of a diagnosis job.
	Query string `json:"query,omitempty"`
	// Since and Until bound a log or change query, as RFC 3339 UTC text.
	Since      string   `json:"since,omitempty"`
	Until      string   `json:"until,omitempty"`
	Namespaces []string `json:"namespaces,omitempty"`
	// Action, FixedParams and AllowedParams describe a Tier 1 remediation;
	// the runner validates Params against AllowedParams again before
	// PreCheck.
	Action        string         `json:"action,omitempty"`
	FixedParams   map[string]any `json:"fixed_params,omitempty"`
	AllowedParams ParamSchema    `json:"allowed_params,omitempty"`
	// Silence, when set, is the maintenance silence the runner consults
	// before reporting a failing probe or running a remediation; a match is
	// reported as WatchJobResult.silenced (and a remediation is skipped).
	Silence *JobSilence `json:"silence,omitempty"`
}

// JobSilence is the SilencePlugin query a runner makes for a job.
type JobSilence struct {
	Provider  string            `json:"provider"`
	Plugin    string            `json:"plugin"`
	Endpoint  string            `json:"endpoint,omitempty"`
	SecretRef string            `json:"secret_ref,omitempty"`
	TagPrefix string            `json:"tag_prefix,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
}

// Encode renders s as WatchJob.spec_json, stamping the schema; it fails when
// the result exceeds MaxRequestBytes.
func (s JobSpec) Encode() (string, error) {
	s.Schema = JobSpecSchema
	raw, err := json.Marshal(s)
	if err != nil {
		return "", fmt.Errorf("watcher: encoding job spec: %w", err)
	}
	if len(raw) > MaxRequestBytes {
		return "", fmt.Errorf("watcher: job spec is %d bytes, over the %d byte limit", len(raw), MaxRequestBytes)
	}
	return string(raw), nil
}

// DecodeJobSpec parses WatchJob.spec_json fail-closed: it must fit
// MaxRequestBytes, carry JobSpecSchema and no unknown field.
func DecodeJobSpec(raw string) (JobSpec, error) {
	if len(raw) > MaxRequestBytes {
		return JobSpec{}, fmt.Errorf("watcher: job spec is %d bytes, over the %d byte limit", len(raw), MaxRequestBytes)
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var s JobSpec
	if err := dec.Decode(&s); err != nil {
		return JobSpec{}, fmt.Errorf("watcher: decoding job spec: %w", err)
	}
	if s.Schema != JobSpecSchema {
		return JobSpec{}, errors.New("watcher: job spec schema is not " + JobSpecSchema)
	}
	return s, nil
}
