package defects

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// NormalizeOptions are the caller-injected inputs of NormalizeWebhook; the
// package reads no clock and generates no randomness.
type NormalizeOptions struct {
	// Source is the configured webhook name (for example "sentry-prod");
	// it defaults to the source kind.
	Source string
	// Repo is the target repository, used when the payload names none.
	Repo string
	// DeliveryID is unique per delivery and seeds deterministic event ids.
	DeliveryID string
	// Now stamps events whose payload carries no timestamp.
	Now time.Time
}

// ErrUnrecognizedPayload reports a body the selected mapper cannot interpret.
var ErrUnrecognizedPayload = errors.New("defects: unrecognized payload for source")

// NormalizeWebhook maps one webhook delivery of the given source kind to
// validated lotan.defect.event/v1 events. The body is bounded by MaxBodyBytes
// and the result by MaxBatchEvents (ErrBodyTooLarge, ErrBatchTooLarge).
// Every free-text field is control-scrubbed and secret/PII-redacted before the
// events are returned, and each event carries its deterministic fingerprint.
// A delivery with nothing actionable (a push without a revert, informational
// logs, Normal k8s events) yields an empty slice and no error. Vendor payloads
// are truncated to the field limits; kind generic rejects oversize fields.
func NormalizeWebhook(kind SourceKind, body []byte, opts NormalizeOptions) ([]Event, error) {
	if err := ValidateBodySize(len(body)); err != nil {
		return nil, err
	}
	if _, ok := ParseSourceKind(string(kind)); !ok {
		return nil, fmt.Errorf("defects: unknown source kind %q", kind)
	}
	if opts.Source == "" {
		opts.Source = string(kind)
	}
	var raw []Event
	var err error
	switch kind {
	case SourceGrafana, SourceAlertmanager:
		raw, err = mapAlertmanager(kind, body, opts)
	case SourceSentry, SourceGlitchTip:
		raw, err = mapSentry(kind, body, opts)
	case SourceOTel:
		raw, err = mapOTel(body, opts)
	case SourceLoki:
		raw, err = mapLoki(body, opts)
	case SourceK8s:
		raw, err = mapK8s(body, opts)
	case SourceGitRevert:
		raw, err = mapGitRevert(body, opts)
	case SourceQAProbe:
		raw, err = mapQAProbe(body, opts)
	default:
		raw, err = mapGeneric(body, opts)
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxBatchEvents {
		return nil, ErrBatchTooLarge
	}
	out := make([]Event, 0, len(raw))
	for i, e := range raw {
		e = finalize(e, kind, opts, i)
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("events[%d]: %w", i, err)
		}
		out = append(out, e)
	}
	return out, nil
}

// finalize sanitizes every free-text field, applies defaults, then derives the
// fingerprint and event id from the sanitized values.
func finalize(e Event, kind SourceKind, opts NormalizeOptions, idx int) Event {
	e.Schema = EventSchema
	e.Source = opts.Source
	if e.SourceKind == "" {
		e.SourceKind = kind
	}
	e.Repo = sanitizeLine(firstNonEmpty(e.Repo, opts.Repo), maxFieldBytes)
	e.Service = sanitizeLine(e.Service, maxFieldBytes)
	e.Environment = sanitizeLine(e.Environment, maxFieldBytes)
	e.ErrorClass = sanitizeLine(e.ErrorClass, maxFieldBytes)
	e.TopFrame = sanitizeLine(e.TopFrame, maxFieldBytes)
	e.DeploySHA = sanitizeLine(e.DeploySHA, maxFieldBytes)
	e.ReleaseVersion = sanitizeLine(e.ReleaseVersion, maxFieldBytes)
	e.Title = sanitizeLine(firstLine(e.Title), MaxTitleBytes)
	if strings.TrimSpace(e.Title) == "" {
		e.Title = firstNonEmpty(e.ErrorClass, e.Service, e.Source)
	}
	e.Message = sanitizeText(e.Message, MaxMessageBytes)
	if !e.Severity.Valid() {
		e.Severity = SeverityP2
	}
	if e.State != StateResolved {
		e.State = StateFiring
	}
	if e.OccurredAt.IsZero() {
		e.OccurredAt = opts.Now
	}
	e.OccurredAt = e.OccurredAt.UTC()

	var frames []string
	for _, f := range e.StackTrace {
		if f = sanitizeLine(f, maxFrameBytes); strings.TrimSpace(f) != "" {
			frames = append(frames, f)
		}
		if len(frames) == MaxStackFrames {
			break
		}
	}
	e.StackTrace = frames

	e.Attributes = finalizeAttributes(e.Attributes)

	e.URL = sanitizeLine(e.URL, maxURLBytes)
	if checkURL(e.URL) != nil {
		e.URL = ""
	}

	e.Fingerprint = Fingerprint(e)
	if e.EventID == "" {
		sum := sha256.Sum256([]byte(strings.Join([]string{e.Source, opts.DeliveryID, strconv.Itoa(idx), e.Fingerprint}, "\x00")))
		e.EventID = "evt-" + hex.EncodeToString(sum[:])[:16]
	} else {
		e.EventID = sanitizeLine(e.EventID, maxIDBytes)
	}
	return e
}

// finalizeAttributes keeps the first MaxAttributes scalar entries by sorted key.
func finalizeAttributes(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]any, len(in))
	for _, k := range keys {
		if len(out) == MaxAttributes {
			break
		}
		key := sanitizeLine(k, maxAttrKeyBytes)
		if key == "" {
			continue
		}
		switch v := in[k].(type) {
		case string:
			out[key] = sanitizeLine(v, maxAttrValueBytes)
		case bool, float64, int, int64:
			out[key] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// ---- shared helpers ----

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// mapSeverity maps vendor level words and p0..p4 to a Severity; unknown is p2.
func mapSeverity(s string) Severity {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "p0", "fatal", "emergency", "page", "alert":
		return SeverityP0
	case "p1", "critical", "crit", "high", "sev1":
		return SeverityP1
	case "p2", "error", "err", "major", "medium", "sev2":
		return SeverityP2
	case "p3", "warning", "warn", "minor", "sev3":
		return SeverityP3
	case "p4", "info", "informational", "low", "debug", "notice", "trace", "none":
		return SeverityP4
	}
	return SeverityP2
}

func parseTime(s string) time.Time {
	s = strings.TrimSpace(s)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil && t.Year() > 1 {
			return t
		}
	}
	return time.Time{}
}

// flexTime reads a JSON string or number holding RFC3339 or a unix timestamp
// in seconds, milliseconds, microseconds or nanoseconds (told apart by
// magnitude). Anything unparsable or outside year [1, 9999] yields the zero
// time, so callers fall back to the delivery time.
func flexTime(raw json.RawMessage) time.Time {
	s := flexString(raw)
	if s == "" {
		return time.Time{}
	}
	if t := parseTime(s); !t.IsZero() {
		return t
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !(f > 0) || math.IsInf(f, 0) {
		return time.Time{}
	}
	switch {
	case f >= 1e17: // nanoseconds
		f /= 1e9
	case f >= 1e14: // microseconds
		f /= 1e6
	case f >= 1e11: // milliseconds
		f /= 1e3
	}
	if f > maxUnixSeconds {
		return time.Time{}
	}
	return time.Unix(int64(f), 0)
}

// maxUnixSeconds is 9999-12-31T23:59:59Z, the last instant of year 9999.
const maxUnixSeconds = 253402300799

func flexString(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func decodeJSON(body []byte, v any) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

var shaRE = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)

func looksLikeSHA(s string) bool { return shaRE.MatchString(s) }

// splitLines splits text into trimmed non-empty lines.
func splitLines(s string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

var frameHintRE = regexp.MustCompile(`^(at\s|File\s|\S+\.\w+:\d+)|\.\w+:\d+`)

// topFrameOf picks the first line of a textual stack that looks like a frame,
// falling back to the first line.
func topFrameOf(lines []string) string {
	for _, l := range lines {
		if frameHintRE.MatchString(l) {
			return l
		}
	}
	if len(lines) > 0 {
		return lines[0]
	}
	return ""
}

func sortedPrefixed(prefix string, m map[string]string, attrs map[string]any) {
	for k, v := range m {
		if strings.TrimSpace(v) != "" {
			attrs[prefix+k] = v
		}
	}
}

// ---- grafana / alertmanager ----

type alertPayload struct {
	Status            string            `json:"status"`
	Alerts            []alertObject     `json:"alerts"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Title             string            `json:"title"`
	Message           string            `json:"message"`
	// Legacy Grafana alerting.
	RuleName string `json:"ruleName"`
	State    string `json:"state"`
	RuleURL  string `json:"ruleUrl"`
}

type alertObject struct {
	Status       string            `json:"status"`
	Labels       map[string]string `json:"labels"`
	Annotations  map[string]string `json:"annotations"`
	StartsAt     string            `json:"startsAt"`
	EndsAt       string            `json:"endsAt"`
	GeneratorURL string            `json:"generatorURL"`
	DashboardURL string            `json:"dashboardURL"`
	PanelURL     string            `json:"panelURL"`
	ValueString  string            `json:"valueString"`
}

func labelFrom(keys []string, maps ...map[string]string) string {
	for _, k := range keys {
		for _, m := range maps {
			if v := strings.TrimSpace(m[k]); v != "" {
				return v
			}
		}
	}
	return ""
}

func mapAlertmanager(kind SourceKind, body []byte, opts NormalizeOptions) ([]Event, error) {
	var p alertPayload
	if err := decodeJSON(body, &p); err != nil {
		return nil, err
	}
	if p.Alerts == nil {
		if kind == SourceGrafana && (p.RuleName != "" || p.State != "") {
			state := StateFiring
			if strings.EqualFold(p.State, "ok") {
				state = StateResolved
			}
			return []Event{{
				Title: firstNonEmpty(p.Title, p.RuleName), ErrorClass: p.RuleName, Message: p.Message,
				State: state, Severity: SeverityP2, URL: p.RuleURL, OccurredAt: opts.Now,
			}}, nil
		}
		return nil, errors.New("missing alerts array")
	}
	top := strings.ToLower(strings.TrimSpace(p.Status))
	out := make([]Event, 0, len(p.Alerts))
	for i, a := range p.Alerts {
		status := firstNonEmpty(strings.ToLower(a.Status), top)
		if status != "firing" && status != "resolved" {
			return nil, fmt.Errorf("alerts[%d]: invalid status %q (want firing or resolved)", i, status)
		}
		lbl, ann := a.Labels, a.Annotations
		name := labelFrom([]string{"alertname"}, lbl, p.CommonLabels)
		summary := labelFrom([]string{"summary"}, ann, p.CommonAnnotations)
		title := firstNonEmpty(summary, name, p.Title, opts.Source)
		if name != "" && summary != "" && !strings.Contains(summary, name) {
			title = name + ": " + summary
		}
		desc := labelFrom([]string{"description", "message"}, ann, p.CommonAnnotations)
		msg := strings.Join(nonEmpty(desc, strings.TrimSpace(a.ValueString)), "\n")
		at := parseTime(a.StartsAt)
		if status == "resolved" {
			if t := parseTime(a.EndsAt); !t.IsZero() {
				at = t
			}
		}
		attrs := map[string]any{}
		sortedPrefixed("label.", lbl, attrs)
		e := Event{
			Service:        labelFrom([]string{"service", "service_name", "app", "job", "component"}, lbl, p.CommonLabels),
			Environment:    labelFrom([]string{"environment", "env"}, lbl, p.CommonLabels),
			Severity:       mapSeverity(labelFrom([]string{"severity", "priority"}, lbl, p.CommonLabels)),
			State:          State(status),
			Title:          title,
			ErrorClass:     name,
			DeploySHA:      labelFrom([]string{"deploy_sha", "commit", "git_sha", "sha", "revision"}, lbl, ann, p.CommonLabels),
			ReleaseVersion: labelFrom([]string{"release", "release_version", "version"}, lbl, p.CommonLabels),
			OccurredAt:     at,
			Message:        msg,
			Attributes:     attrs,
			URL:            firstNonEmpty(a.GeneratorURL, a.PanelURL, a.DashboardURL, p.ExternalURL),
		}
		out = append(out, e)
	}
	return out, nil
}

func nonEmpty(vs ...string) []string {
	var out []string
	for _, v := range vs {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// ---- sentry / glitchtip ----

type sentryFrame struct {
	Filename string `json:"filename"`
	AbsPath  string `json:"abs_path"`
	Function string `json:"function"`
	Module   string `json:"module"`
	Lineno   int    `json:"lineno"`
	InApp    *bool  `json:"in_app"`
}

type sentryException struct {
	Type       string `json:"type"`
	Value      string `json:"value"`
	Stacktrace struct {
		Frames []sentryFrame `json:"frames"`
	} `json:"stacktrace"`
}

type sentryEvent struct {
	EventID     string          `json:"event_id"`
	Title       string          `json:"title"`
	Message     string          `json:"message"`
	Level       string          `json:"level"`
	Environment string          `json:"environment"`
	Release     string          `json:"release"`
	Culprit     string          `json:"culprit"`
	Timestamp   json.RawMessage `json:"timestamp"`
	Datetime    string          `json:"datetime"`
	WebURL      string          `json:"web_url"`
	URL         string          `json:"url"`
	Tags        json.RawMessage `json:"tags"`
	Exception   struct {
		Values []sentryException `json:"values"`
	} `json:"exception"`
}

type sentryIssue struct {
	Title     string `json:"title"`
	Culprit   string `json:"culprit"`
	Level     string `json:"level"`
	Status    string `json:"status"`
	Permalink string `json:"permalink"`
	WebURL    string `json:"web_url"`
	Project   struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	} `json:"project"`
	Metadata struct {
		Type     string `json:"type"`
		Value    string `json:"value"`
		Filename string `json:"filename"`
		Function string `json:"function"`
	} `json:"metadata"`
	LastSeen string `json:"lastSeen"`
}

type sentryPayload struct {
	Action string `json:"action"`
	Data   struct {
		Issue *sentryIssue `json:"issue"`
		Event *sentryEvent `json:"event"`
		Error *sentryEvent `json:"error"`
	} `json:"data"`
	// Legacy Sentry webhook and GlitchTip alert payloads.
	Event       *sentryEvent `json:"event"`
	ProjectName string       `json:"project_name"`
	Project     string       `json:"project"`
	URL         string       `json:"url"`
	Message     string       `json:"message"`
	Culprit     string       `json:"culprit"`
	Level       string       `json:"level"`
	Attachments []struct {
		Title     string `json:"title"`
		TitleLink string `json:"title_link"`
		Text      string `json:"text"`
		Color     string `json:"color"`
		Fields    []struct {
			Title string `json:"title"`
			Value string `json:"value"`
		} `json:"fields"`
	} `json:"attachments"`
}

func mapSentry(kind SourceKind, body []byte, opts NormalizeOptions) ([]Event, error) {
	var p sentryPayload
	if err := decodeJSON(body, &p); err != nil {
		return nil, err
	}
	state := StateFiring
	if strings.EqualFold(p.Action, "resolved") {
		state = StateResolved
	}
	ev := p.Data.Event
	if ev == nil {
		ev = p.Data.Error
	}
	if ev == nil {
		ev = p.Event
	}
	issue := p.Data.Issue
	switch {
	case ev != nil || issue != nil:
		e := Event{State: state, OccurredAt: opts.Now}
		service := firstNonEmpty(p.ProjectName, p.Project)
		if issue != nil {
			service = firstNonEmpty(issue.Project.Slug, issue.Project.Name, service)
			e.Title = firstNonEmpty(issue.Title, issue.Metadata.Value)
			e.ErrorClass = issue.Metadata.Type
			e.Message = issue.Metadata.Value
			e.Severity = mapSeverity(issue.Level)
			e.URL = firstNonEmpty(issue.WebURL, issue.Permalink)
			if issue.Metadata.Filename != "" || issue.Metadata.Function != "" {
				e.TopFrame = strings.TrimSpace(issue.Metadata.Filename + " in " + issue.Metadata.Function)
			}
			if t := parseTime(issue.LastSeen); !t.IsZero() {
				e.OccurredAt = t
			}
			if strings.EqualFold(issue.Status, "resolved") {
				e.State = StateResolved
			}
		}
		if ev != nil {
			applySentryEvent(&e, ev)
			service = firstNonEmpty(service, tagValue(ev.Tags, "project"))
			e.URL = firstNonEmpty(e.URL, ev.WebURL, ev.URL, p.URL)
		}
		e.Service = service
		return []Event{e}, nil
	case len(p.Attachments) > 0: // GlitchTip (Slack-compatible alert)
		out := make([]Event, 0, len(p.Attachments))
		for _, a := range p.Attachments {
			e := Event{
				Title: firstNonEmpty(a.Title, p.Message), Message: a.Text, URL: a.TitleLink,
				State: state, Severity: SeverityP2, OccurredAt: opts.Now,
			}
			for _, f := range a.Fields {
				switch strings.ToLower(strings.TrimSpace(f.Title)) {
				case "project":
					e.Service = f.Value
				case "environment":
					e.Environment = f.Value
				case "release":
					e.ReleaseVersion = f.Value
				case "level":
					e.Severity = mapSeverity(f.Value)
				}
			}
			out = append(out, e)
		}
		return out, nil
	case p.Message != "" || p.Level != "":
		return []Event{{
			Title: p.Message, Message: p.Message, Severity: mapSeverity(p.Level),
			Service: firstNonEmpty(p.ProjectName, p.Project), URL: p.URL, State: state,
			TopFrame: p.Culprit, OccurredAt: opts.Now,
		}}, nil
	}
	return nil, fmt.Errorf("%w %q", ErrUnrecognizedPayload, kind)
}

func applySentryEvent(e *Event, ev *sentryEvent) {
	e.Title = firstNonEmpty(e.Title, ev.Title, ev.Message, ev.Culprit)
	e.Message = firstNonEmpty(ev.Message, e.Message)
	if ev.Level != "" {
		e.Severity = mapSeverity(ev.Level)
	}
	if e.Severity == "" {
		e.Severity = SeverityP2
	}
	e.Environment = firstNonEmpty(ev.Environment, tagValue(ev.Tags, "environment"))
	e.ReleaseVersion = firstNonEmpty(ev.Release, tagValue(ev.Tags, "release"))
	e.DeploySHA = firstNonEmpty(tagValue(ev.Tags, "deploy_sha"), tagValue(ev.Tags, "commit"))
	if e.DeploySHA == "" && looksLikeSHA(e.ReleaseVersion) {
		e.DeploySHA = e.ReleaseVersion
	}
	if t := firstTime(flexTime(ev.Timestamp), parseTime(ev.Datetime)); !t.IsZero() {
		e.OccurredAt = t
	}
	if n := len(ev.Exception.Values); n > 0 {
		// Sentry lists the outermost exception last.
		x := ev.Exception.Values[n-1]
		e.ErrorClass = firstNonEmpty(x.Type, e.ErrorClass)
		if x.Value != "" {
			e.Message = x.Value
		}
		e.Title = firstNonEmpty(e.Title, strings.TrimSpace(x.Type+": "+x.Value))
		frames := x.Stacktrace.Frames
		top := ""
		for i := len(frames) - 1; i >= 0; i-- { // newest first
			f := formatSentryFrame(frames[i])
			e.StackTrace = append(e.StackTrace, f)
			if top == "" && (frames[i].InApp != nil && *frames[i].InApp) {
				top = f
			}
		}
		if top == "" && len(e.StackTrace) > 0 {
			top = e.StackTrace[0]
		}
		e.TopFrame = firstNonEmpty(top, e.TopFrame)
	}
	if e.TopFrame == "" {
		e.TopFrame = ev.Culprit
	}
}

func formatSentryFrame(f sentryFrame) string {
	file := firstNonEmpty(f.Filename, f.AbsPath, f.Module)
	loc := file
	if f.Lineno > 0 {
		loc = file + ":" + strconv.Itoa(f.Lineno)
	}
	if f.Function == "" {
		return loc
	}
	return loc + " in " + f.Function
}

func firstTime(ts ...time.Time) time.Time {
	for _, t := range ts {
		if !t.IsZero() {
			return t
		}
	}
	return time.Time{}
}

// tagValue reads Sentry tags, either [[key, value], ...] or [{key, value}, ...].
func tagValue(raw json.RawMessage, key string) string {
	var pairs [][]string
	if json.Unmarshal(raw, &pairs) == nil {
		for _, p := range pairs {
			if len(p) == 2 && p[0] == key {
				return p[1]
			}
		}
		return ""
	}
	var objs []struct{ Key, Value string }
	if json.Unmarshal(raw, &objs) == nil {
		for _, o := range objs {
			if o.Key == key {
				return o.Value
			}
		}
	}
	return ""
}

// ---- otel (OTLP/JSON logs and traces) ----

type otlpValue struct {
	String *string  `json:"stringValue"`
	Int    any      `json:"intValue"`
	Bool   *bool    `json:"boolValue"`
	Double *float64 `json:"doubleValue"`
}

type otlpAttr struct {
	Key   string    `json:"key"`
	Value otlpValue `json:"value"`
}

func otlpAttrs(attrs []otlpAttr) map[string]any {
	out := make(map[string]any, len(attrs))
	for _, a := range attrs {
		switch {
		case a.Value.String != nil:
			out[a.Key] = *a.Value.String
		case a.Value.Bool != nil:
			out[a.Key] = *a.Value.Bool
		case a.Value.Double != nil:
			out[a.Key] = *a.Value.Double
		case a.Value.Int != nil:
			switch n := a.Value.Int.(type) {
			case string:
				if i, err := strconv.ParseInt(n, 10, 64); err == nil {
					out[a.Key] = i
				}
			case float64:
				out[a.Key] = int64(n)
			}
		}
	}
	return out
}

func attrString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

type otlpResource struct {
	Resource struct {
		Attributes []otlpAttr `json:"attributes"`
	} `json:"resource"`
}

type otlpPayload struct {
	ResourceLogs []struct {
		otlpResource
		ScopeLogs []struct {
			LogRecords []struct {
				TimeUnixNano   json.RawMessage `json:"timeUnixNano"`
				SeverityNumber int             `json:"severityNumber"`
				SeverityText   string          `json:"severityText"`
				Body           otlpValue       `json:"body"`
				Attributes     []otlpAttr      `json:"attributes"`
			} `json:"logRecords"`
		} `json:"scopeLogs"`
	} `json:"resourceLogs"`
	ResourceSpans []struct {
		otlpResource
		ScopeSpans []struct {
			Spans []struct {
				Name       string          `json:"name"`
				StartTime  json.RawMessage `json:"startTimeUnixNano"`
				EndTime    json.RawMessage `json:"endTimeUnixNano"`
				Attributes []otlpAttr      `json:"attributes"`
				Status     struct {
					Code    json.RawMessage `json:"code"`
					Message string          `json:"message"`
				} `json:"status"`
				Events []struct {
					Name         string          `json:"name"`
					TimeUnixNano json.RawMessage `json:"timeUnixNano"`
					Attributes   []otlpAttr      `json:"attributes"`
				} `json:"events"`
			} `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

// mapOTel maps OTLP/JSON. Log records below WARN (severityNumber 1..12) are
// dropped as non-defects; spans become defects only when their status is ERROR.
func mapOTel(body []byte, opts NormalizeOptions) ([]Event, error) {
	var p otlpPayload
	if err := decodeJSON(body, &p); err != nil {
		return nil, err
	}
	if p.ResourceLogs == nil && p.ResourceSpans == nil {
		return nil, fmt.Errorf("%w %q", ErrUnrecognizedPayload, SourceOTel)
	}
	var out []Event
	common := func(res map[string]any, attrs map[string]any, e *Event) {
		merged := map[string]any{}
		for k, v := range res {
			merged[k] = v
		}
		for k, v := range attrs {
			merged[k] = v
		}
		e.Service = attrString(merged, "service.name")
		e.Environment = attrString(merged, "deployment.environment.name", "deployment.environment")
		e.ReleaseVersion = attrString(merged, "service.version")
		e.DeploySHA = attrString(merged, "vcs.revision", "git.commit.sha", "deploy_sha")
		e.ErrorClass = firstNonEmpty(attrString(merged, "exception.type"), e.ErrorClass)
		if st := attrString(merged, "exception.stacktrace"); st != "" {
			e.StackTrace = splitLines(st)
			e.TopFrame = topFrameOf(e.StackTrace)
		}
		if m := attrString(merged, "exception.message"); m != "" {
			e.Message = m
		}
		e.Attributes = map[string]any{}
		for k, v := range attrs {
			if !strings.HasPrefix(k, "exception.") {
				e.Attributes[k] = v
			}
		}
	}
	for _, rl := range p.ResourceLogs {
		res := otlpAttrs(rl.Resource.Attributes)
		for _, sl := range rl.ScopeLogs {
			for _, r := range sl.LogRecords {
				if r.SeverityNumber > 0 && r.SeverityNumber < 13 {
					continue
				}
				e := Event{State: StateFiring, OccurredAt: firstTime(flexTime(r.TimeUnixNano), opts.Now)}
				switch {
				case r.SeverityNumber >= 21:
					e.Severity = SeverityP0
				case r.SeverityNumber >= 17:
					e.Severity = SeverityP2
				case r.SeverityNumber >= 13:
					e.Severity = SeverityP3
				default:
					e.Severity = mapSeverity(r.SeverityText)
				}
				if r.Body.String != nil {
					e.Message = *r.Body.String
					e.Title = firstLine(*r.Body.String)
				}
				common(res, otlpAttrs(r.Attributes), &e)
				if e.Title == "" {
					e.Title = firstNonEmpty(e.ErrorClass, e.Message)
				}
				out = append(out, e)
			}
		}
	}
	for _, rs := range p.ResourceSpans {
		res := otlpAttrs(rs.Resource.Attributes)
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				code := strings.Trim(flexString(sp.Status.Code), `"`)
				if code != "2" && code != "STATUS_CODE_ERROR" && !strings.EqualFold(code, "error") {
					continue
				}
				e := Event{
					State: StateFiring, Severity: SeverityP2, Message: sp.Status.Message,
					Title:      firstNonEmpty(sp.Name, sp.Status.Message),
					OccurredAt: firstTime(flexTime(sp.EndTime), flexTime(sp.StartTime), opts.Now),
				}
				attrs := otlpAttrs(sp.Attributes)
				for _, ev := range sp.Events {
					if ev.Name == "exception" {
						for k, v := range otlpAttrs(ev.Attributes) {
							attrs[k] = v
						}
					}
				}
				common(res, attrs, &e)
				if e.Message == "" {
					e.Message = sp.Status.Message
				}
				out = append(out, e)
			}
		}
	}
	return out, nil
}

// ---- loki ----

type lokiStream struct {
	Stream map[string]string   `json:"stream"`
	Values [][]json.RawMessage `json:"values"`
}

type lokiPayload struct {
	Streams []lokiStream `json:"streams"`
	Data    struct {
		Result []lokiStream `json:"result"`
	} `json:"data"`
}

var lineLevelRE = regexp.MustCompile(`(?i)\b(?:level|lvl|severity)["']?\s*[=:]\s*["']?(fatal|panic|critical|error|err|warn(?:ing)?|info|debug|trace)\b`)

// mapLoki maps Loki push and query_range streams; lines whose level is
// explicitly info, debug or trace are dropped as non-defects.
func mapLoki(body []byte, opts NormalizeOptions) ([]Event, error) {
	var p lokiPayload
	if err := decodeJSON(body, &p); err != nil {
		return nil, err
	}
	streams := append(p.Streams, p.Data.Result...)
	if streams == nil {
		return nil, fmt.Errorf("%w %q", ErrUnrecognizedPayload, SourceLoki)
	}
	var out []Event
	for _, s := range streams {
		for _, v := range s.Values {
			if len(v) < 2 {
				continue
			}
			var line string
			if json.Unmarshal(v[1], &line) != nil {
				continue
			}
			level := firstNonEmpty(s.Stream["detected_level"], s.Stream["level"], s.Stream["severity"])
			if level == "" {
				if m := lineLevelRE.FindStringSubmatch(line); m != nil {
					level = m[1]
				}
			}
			sev := SeverityP2
			if level != "" {
				sev = mapSeverity(level)
				if lv := strings.ToLower(level); lv == "panic" {
					sev = SeverityP0
				}
				if sev == SeverityP4 {
					continue
				}
			}
			attrs := map[string]any{}
			sortedPrefixed("label.", s.Stream, attrs)
			out = append(out, Event{
				Service:     labelFrom([]string{"service_name", "service", "app", "job", "container"}, s.Stream),
				Environment: labelFrom([]string{"environment", "env"}, s.Stream),
				Severity:    sev, State: StateFiring,
				Title: firstLine(line), Message: line,
				DeploySHA:  labelFrom([]string{"deploy_sha", "commit", "revision"}, s.Stream),
				OccurredAt: firstTime(flexTime(v[0]), opts.Now),
				Attributes: attrs,
			})
		}
	}
	return out, nil
}

// ---- k8s ----

type k8sObject struct {
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type k8sEvent struct {
	Type           string          `json:"type"`
	Reason         string          `json:"reason"`
	Message        string          `json:"message"`
	Note           string          `json:"note"`
	InvolvedObject k8sObject       `json:"involvedObject"`
	Regarding      k8sObject       `json:"regarding"`
	FirstTimestamp json.RawMessage `json:"firstTimestamp"`
	LastTimestamp  json.RawMessage `json:"lastTimestamp"`
	EventTime      json.RawMessage `json:"eventTime"`
	Metadata       struct {
		Namespace         string          `json:"namespace"`
		CreationTimestamp json.RawMessage `json:"creationTimestamp"`
	} `json:"metadata"`
	Series struct {
		LastObservedTime json.RawMessage `json:"lastObservedTime"`
	} `json:"series"`
	Items  []k8sEvent `json:"items"`
	Object *k8sEvent  `json:"object"`
}

var (
	podHashRE = regexp.MustCompile(`-[a-z0-9]{8,10}-[a-z0-9]{5}$`)
	// severeK8sReasons are Warning reasons that mean a workload is down or
	// being killed, mapped to p2 instead of p3.
	severeK8sReasons = map[string]bool{
		"OOMKilling": true, "OOMKilled": true, "CrashLoopBackOff": true, "BackOff": true,
		"Evicted": true, "Failed": true, "FailedScheduling": true, "FailedMount": true,
		"ErrImagePull": true, "ImagePullBackOff": true, "Unhealthy": true,
	}
)

// mapK8s maps Kubernetes Event, EventList, watch-wrapped and array payloads;
// Normal events are dropped, Warning events become p3 (p2 for severe reasons).
func mapK8s(body []byte, opts NormalizeOptions) ([]Event, error) {
	var evs []k8sEvent
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if err := decodeJSON(trimmed, &evs); err != nil {
			return nil, err
		}
	} else {
		var one k8sEvent
		if err := decodeJSON(trimmed, &one); err != nil {
			return nil, err
		}
		switch {
		case one.Object != nil:
			evs = []k8sEvent{*one.Object}
		case one.Items != nil:
			evs = one.Items
		case one.Reason != "" || one.Message != "" || one.Note != "":
			evs = []k8sEvent{one}
		default:
			return nil, fmt.Errorf("%w %q", ErrUnrecognizedPayload, SourceK8s)
		}
	}
	var out []Event
	for _, ev := range evs {
		if strings.EqualFold(ev.Type, "Normal") {
			continue
		}
		obj := ev.InvolvedObject
		if obj.Name == "" {
			obj = ev.Regarding
		}
		ns := firstNonEmpty(obj.Namespace, ev.Metadata.Namespace)
		workload := podHashRE.ReplaceAllString(obj.Name, "")
		service := workload
		if ns != "" {
			service = ns + "/" + workload
		}
		sev := SeverityP3
		if severeK8sReasons[ev.Reason] {
			sev = SeverityP2
		}
		out = append(out, Event{
			Service: service, Severity: sev, State: StateFiring,
			Title:      strings.TrimSpace(ev.Reason + ": " + obj.Kind + "/" + workload),
			ErrorClass: ev.Reason,
			Message:    firstNonEmpty(ev.Message, ev.Note),
			OccurredAt: firstTime(flexTime(ev.LastTimestamp), flexTime(ev.Series.LastObservedTime), flexTime(ev.EventTime), flexTime(ev.FirstTimestamp), flexTime(ev.Metadata.CreationTimestamp), opts.Now),
			Attributes: map[string]any{"k8s.namespace": ns, "k8s.kind": obj.Kind, "k8s.name": obj.Name},
		})
	}
	return out, nil
}

// ---- git-revert (inbound forge signal; Lotan never reverts main itself) ----

type gitCommit struct {
	ID        string `json:"id"`
	SHA       string `json:"sha"`
	Message   string `json:"message"`
	Timestamp string `json:"timestamp"`
	URL       string `json:"url"`
}

type gitPayload struct {
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
	Project struct {
		Path string `json:"path_with_namespace"`
	} `json:"project"`
	Ref        string      `json:"ref"`
	Commits    []gitCommit `json:"commits"`
	HeadCommit *gitCommit  `json:"head_commit"`
	PullReq    *struct {
		Merged         bool   `json:"merged"`
		Title          string `json:"title"`
		Body           string `json:"body"`
		MergeCommitSHA string `json:"merge_commit_sha"`
		HTMLURL        string `json:"html_url"`
		MergedAt       string `json:"merged_at"`
	} `json:"pull_request"`
	// Flat form.
	Repo string `json:"repo"`
	gitCommit
}

var revertedRE = regexp.MustCompile(`(?i)this reverts commit ([0-9a-f]{7,40})`)

func mapGitRevert(body []byte, opts NormalizeOptions) ([]Event, error) {
	var p gitPayload
	if err := decodeJSON(body, &p); err != nil {
		return nil, err
	}
	commits := append([]gitCommit(nil), p.Commits...)
	if p.HeadCommit != nil {
		commits = append(commits, *p.HeadCommit)
	}
	if pr := p.PullReq; pr != nil && pr.Merged {
		commits = append(commits, gitCommit{ID: pr.MergeCommitSHA, Message: pr.Title + "\n\n" + pr.Body, Timestamp: pr.MergedAt, URL: pr.HTMLURL})
	}
	if p.Message != "" {
		commits = append(commits, p.gitCommit)
	}
	repo := firstNonEmpty(p.Repository.FullName, p.Project.Path, p.Repo)
	seen := map[string]bool{}
	var out []Event
	for _, c := range commits {
		id := firstNonEmpty(c.ID, c.SHA)
		subject := firstLine(c.Message)
		reverted := ""
		if m := revertedRE.FindStringSubmatch(c.Message); m != nil {
			reverted = strings.ToLower(m[1])
		}
		isRevert := reverted != "" || strings.HasPrefix(strings.ToLower(subject), "revert ")
		if !isRevert || (id != "" && seen[id]) {
			continue
		}
		seen[id] = true
		ref := firstNonEmpty(reverted, id)
		attrs := map[string]any{}
		if id != "" {
			attrs["revert_commit"] = id
		}
		if reverted != "" {
			attrs["reverted_commit"] = reverted
		}
		if p.Ref != "" {
			attrs["ref"] = p.Ref
		}
		out = append(out, Event{
			Repo: repo, Service: repo, Severity: SeverityP1, State: StateFiring,
			Title: "Revert: " + strings.TrimSpace(strings.TrimPrefix(subject, "Revert ")), ErrorClass: "git-revert",
			TopFrame: ref, DeploySHA: reverted, Message: c.Message,
			OccurredAt: firstTime(parseTime(c.Timestamp), opts.Now), URL: c.URL, Attributes: attrs,
		})
	}
	return out, nil
}

// ---- qa-probe ----

type qaProbe struct {
	Repo      string   `json:"repo"`
	Probe     string   `json:"probe"`
	Invariant string   `json:"invariant"`
	Command   string   `json:"command"`
	Expected  string   `json:"expected"`
	Observed  string   `json:"observed"`
	Severity  string   `json:"severity"`
	HeadSHA   string   `json:"head_sha"`
	BaseRef   string   `json:"base_ref"`
	Paths     []string `json:"paths"`
	ExitCode  *int     `json:"exit_code"`
	URL       string   `json:"url"`
	At        string   `json:"occurred_at"`
}

func mapQAProbe(body []byte, opts NormalizeOptions) ([]Event, error) {
	var env struct {
		qaProbe
		Findings []qaProbe `json:"findings"`
	}
	if err := decodeJSON(body, &env); err != nil {
		return nil, err
	}
	probes := env.Findings
	if probes == nil {
		if env.Probe == "" && env.Invariant == "" && env.Observed == "" {
			return nil, fmt.Errorf("%w %q", ErrUnrecognizedPayload, SourceQAProbe)
		}
		probes = []qaProbe{env.qaProbe}
	}
	out := make([]Event, 0, len(probes))
	for _, q := range probes {
		var msg []string
		if q.Command != "" {
			msg = append(msg, "command: "+q.Command)
		}
		if q.Expected != "" {
			msg = append(msg, "expected: "+q.Expected)
		}
		if q.Observed != "" {
			msg = append(msg, "observed: "+q.Observed)
		}
		attrs := map[string]any{}
		if q.BaseRef != "" {
			attrs["base_ref"] = q.BaseRef
		}
		if q.ExitCode != nil {
			attrs["exit_code"] = int64(*q.ExitCode)
		}
		top := ""
		if len(q.Paths) > 0 {
			top = q.Paths[0]
		}
		out = append(out, Event{
			Repo: q.Repo, Service: q.Repo, Severity: mapSeverity(q.Severity), State: StateFiring,
			Title:      "qa-probe: " + firstNonEmpty(q.Invariant, q.Probe),
			ErrorClass: "qa-probe:" + q.Probe, TopFrame: top, DeploySHA: q.HeadSHA,
			Message: strings.Join(msg, "\n"), URL: q.URL, Attributes: attrs,
			OccurredAt: firstTime(parseTime(q.At), opts.Now),
		})
	}
	return out, nil
}

// ---- generic (canonical lotan.defect.event/v1) ----

// mapGeneric accepts one event, an array of events, or {"events": [...]}. It is
// strict: unknown fields, a wrong schema, an unknown source_kind or any field
// over its limit rejects the delivery. Supplied fingerprints are ignored and
// recomputed.
func mapGeneric(body []byte, opts NormalizeOptions) ([]Event, error) {
	trimmed := bytes.TrimSpace(body)
	var raws []json.RawMessage
	switch {
	case len(trimmed) > 0 && trimmed[0] == '[':
		if err := decodeJSON(trimmed, &raws); err != nil {
			return nil, err
		}
	default:
		var wrap struct {
			Events []json.RawMessage `json:"events"`
		}
		if json.Unmarshal(trimmed, &wrap) == nil && wrap.Events != nil {
			raws = wrap.Events
		} else {
			raws = []json.RawMessage{trimmed}
		}
	}
	if len(raws) > MaxBatchEvents {
		return nil, ErrBatchTooLarge
	}
	out := make([]Event, 0, len(raws))
	for i, r := range raws {
		var e Event
		dec := json.NewDecoder(bytes.NewReader(r))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("events[%d]: invalid event: %w", i, err)
		}
		if err := dec.Decode(&struct{}{}); err != io.EOF {
			return nil, fmt.Errorf("events[%d]: invalid event: trailing data", i)
		}
		if e.Schema != "" && e.Schema != EventSchema {
			return nil, fmt.Errorf("events[%d]: schema %q, want %q", i, e.Schema, EventSchema)
		}
		if e.SourceKind != "" {
			if _, ok := ParseSourceKind(string(e.SourceKind)); !ok {
				return nil, fmt.Errorf("events[%d]: source_kind %q invalid", i, e.SourceKind)
			}
		}
		if e.Severity != "" && !e.Severity.Valid() {
			return nil, fmt.Errorf("events[%d]: severity %q invalid", i, e.Severity)
		}
		if e.State != "" && e.State != StateFiring && e.State != StateResolved {
			return nil, fmt.Errorf("events[%d]: state %q invalid", i, e.State)
		}
		if strings.TrimSpace(e.Title) == "" {
			return nil, fmt.Errorf("events[%d]: title required", i)
		}
		if err := e.check(false); err != nil {
			return nil, fmt.Errorf("events[%d]: %w", i, err)
		}
		out = append(out, e)
	}
	return out, nil
}
