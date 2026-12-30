package audit

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"

	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Schema is the versioned schema identifier stamped on every audit Event.
const Schema = "lotan.fleet.audit/v1"

const (
	maxTokenBytes  = 128
	maxDetailBytes = 512
	maxFields      = 16
)

// Category groups related fleet audit events.
type Category string

const (
	CategoryFleet    Category = "fleet"
	CategoryHarness  Category = "harness"
	CategoryThrottle Category = "throttle"
	CategoryWorker   Category = "worker"
	CategoryACP      Category = "acp"
)

// Outcome is the normalized verdict of an audited fleet operation.
type Outcome string

const (
	OutcomeOK      Outcome = "ok"
	OutcomeDenied  Outcome = "denied"
	OutcomeFailed  Outcome = "failed"
	OutcomeRetried Outcome = "retried"
	OutcomeSkipped Outcome = "skipped"
)

// Event is one structured audit record for a dynamic fleet operation.
type Event struct {
	Schema    string         `json:"schema"`
	Timestamp string         `json:"ts"`
	Category  Category       `json:"category"`
	Action    string         `json:"action"`
	Outcome   Outcome        `json:"outcome"`
	Actor     string         `json:"actor,omitempty"`
	RunID     string         `json:"run_id,omitempty"`
	BeadID    string         `json:"bead_id,omitempty"`
	Harness   string         `json:"harness,omitempty"`
	Provider  string         `json:"provider,omitempty"`
	Reason    string         `json:"reason,omitempty"`
	Detail    string         `json:"detail,omitempty"`
	Fields    map[string]any `json:"fields,omitempty"`
}

// Sink persists or exports one sanitized audit Event.
type Sink interface {
	Emit(ctx context.Context, ev Event) error
}

// SinkFunc adapts a function to a Sink.
type SinkFunc func(ctx context.Context, ev Event) error

// Emit implements Sink.
func (f SinkFunc) Emit(ctx context.Context, ev Event) error {
	if f == nil {
		return nil
	}
	return f(ctx, ev)
}

// MultiSink fans each Event out to every non-nil sink.
type MultiSink struct {
	sinks []Sink
}

// NewMultiSink returns a Sink that forwards every Event to all non-nil sinks.
func NewMultiSink(sinks ...Sink) *MultiSink {
	out := make([]Sink, 0, len(sinks))
	for _, s := range sinks {
		if s != nil {
			out = append(out, s)
		}
	}
	return &MultiSink{sinks: out}
}

// Emit forwards ev to every sink and returns the first non-nil error.
func (m *MultiSink) Emit(ctx context.Context, ev Event) error {
	var firstErr error
	for _, s := range m.sinks {
		if err := s.Emit(ctx, ev); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Logger stamps, sanitizes, and emits audit Events to a Sink.
type Logger struct {
	sink  Sink
	clock func() time.Time
}

// NewLogger constructs a Logger writing to sink. A nil clock defaults to
// time.Now.
func NewLogger(sink Sink, clock func() time.Time) *Logger {
	if clock == nil {
		clock = time.Now
	}
	return &Logger{sink: sink, clock: clock}
}

// Record stamps Schema and Timestamp (when unset), sanitizes ev (redacting
// secrets, stripping control characters, and bounding field sizes), and emits
// it to the configured Sink. It never panics and is a no-op when l or its Sink
// is nil.
func (l *Logger) Record(ctx context.Context, ev Event) {
	defer func() { _ = recover() }()
	if l == nil || l.sink == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ev.Timestamp == "" {
		ev.Timestamp = l.clock().UTC().Format(time.RFC3339Nano)
	}
	clean := Sanitize(ev)
	_ = l.sink.Emit(ctx, clean)
}

var (
	defaultLogger atomic.Pointer[Logger]
	builtinLogger = NewLogger(CurrentOTelSink(), time.Now)
)

// Default returns the process-wide audit Logger. When SetDefault has not been
// called (or was reset with nil), it emits to telemetry.Current()'s OTel logger.
func Default() *Logger {
	if l := defaultLogger.Load(); l != nil {
		return l
	}
	return builtinLogger
}

// SetDefault replaces the process-wide audit Logger. Passing nil restores the
// built-in OTel logger backed by telemetry.Current().
func SetDefault(l *Logger) {
	defaultLogger.Store(l)
}

// Record emits ev through the process-wide Default() audit Logger.
func Record(ctx context.Context, ev Event) {
	Default().Record(ctx, ev)
}

// Sanitize returns a copy of ev with Schema populated, all strings redacted
// via redact.Secrets, control/format/line-separator runes removed, lengths
// bounded, and Fields scrubbed via redact.Value and capped at maxFields keys.
func Sanitize(ev Event) Event {
	ev.Schema = Schema
	ev.Timestamp = sanitizeString(ev.Timestamp, maxTokenBytes)
	ev.Category = Category(sanitizeString(string(ev.Category), maxTokenBytes))
	if ev.Category == "" {
		ev.Category = CategoryFleet
	}
	ev.Action = sanitizeString(ev.Action, maxTokenBytes)
	if ev.Action == "" {
		ev.Action = "unknown"
	}
	ev.Outcome = Outcome(sanitizeString(string(ev.Outcome), maxTokenBytes))
	if ev.Outcome == "" {
		ev.Outcome = OutcomeOK
	}
	ev.Actor = sanitizeString(ev.Actor, maxTokenBytes)
	ev.RunID = sanitizeString(ev.RunID, maxTokenBytes)
	ev.BeadID = sanitizeString(ev.BeadID, maxTokenBytes)
	ev.Harness = sanitizeString(ev.Harness, maxTokenBytes)
	ev.Provider = sanitizeString(ev.Provider, maxTokenBytes)
	ev.Reason = sanitizeString(ev.Reason, maxTokenBytes)
	ev.Detail = sanitizeString(ev.Detail, maxDetailBytes)
	ev.Fields = sanitizeFields(ev.Fields)
	return ev
}

func sanitizeString(s string, maxBytes int) string {
	if s == "" {
		return ""
	}
	// Strip control/format/line-separator characters first so embedded
	// newlines cannot split a credential away from redact.Secrets' regexes
	// or forge an NDJSON line.
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
	s = redact.Secrets(strings.TrimSpace(s))
	if maxBytes > 0 && len(s) > maxBytes {
		return truncateUTF8(s, maxBytes)
	}
	return s
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && (s[n]&0xc0) == 0x80 {
		n--
	}
	return s[:n]
}

func sanitizeFields(fields map[string]any) map[string]any {
	if len(fields) == 0 {
		return nil
	}
	scrubbed, ok := redact.Value(fields).(map[string]any)
	if !ok || len(scrubbed) == 0 {
		return nil
	}
	keys := make([]string, 0, len(scrubbed))
	for k := range scrubbed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > maxFields {
		keys = keys[:maxFields]
	}
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		cleanKey := sanitizeString(k, maxTokenBytes)
		if cleanKey == "" {
			continue
		}
		out[cleanKey] = sanitizeFieldValue(scrubbed[k])
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeFieldValue(v any) any {
	switch x := v.(type) {
	case string:
		return sanitizeString(x, maxDetailBytes)
	case []string:
		n := min(len(x), maxFields)
		out := make([]string, n)
		for i := range n {
			out[i] = sanitizeString(x[i], maxTokenBytes)
		}
		return out
	case []any:
		n := min(len(x), maxFields)
		out := make([]any, n)
		for i := range n {
			out[i] = sanitizeFieldValue(x[i])
		}
		return out
	case map[string]any:
		return sanitizeFields(x)
	default:
		return v
	}
}

// OTelSink returns a Sink that emits audit Events as OpenTelemetry log records
// on p.Logger(). When p is nil or disabled, Emit is a no-op.
func OTelSink(p *telemetry.Providers) Sink {
	return SinkFunc(func(ctx context.Context, ev Event) error {
		emitOTel(ctx, p, ev)
		return nil
	})
}

// CurrentOTelSink returns a Sink that emits audit Events on
// telemetry.Current().Logger() at emit time, so swapping telemetry.Current()
// (such as in telemetrytest.Install) is observed immediately.
func CurrentOTelSink() Sink {
	return SinkFunc(func(ctx context.Context, ev Event) error {
		emitOTel(ctx, telemetry.Current(), ev)
		return nil
	})
}

func emitOTel(ctx context.Context, p *telemetry.Providers, ev Event) {
	if p == nil || !p.Enabled() {
		return
	}
	var r log.Record
	if ts, err := time.Parse(time.RFC3339Nano, ev.Timestamp); err == nil {
		r.SetTimestamp(ts)
	} else {
		r.SetTimestamp(time.Now().UTC())
	}
	switch ev.Outcome {
	case OutcomeFailed:
		r.SetSeverity(log.SeverityError)
		r.SetSeverityText("ERROR")
	case OutcomeDenied, OutcomeRetried:
		r.SetSeverity(log.SeverityWarn)
		r.SetSeverityText("WARN")
	default:
		r.SetSeverity(log.SeverityInfo)
		r.SetSeverityText("INFO")
	}
	r.SetBody(attribute.StringValue("audit." + ev.Action))

	attrs := []attribute.KeyValue{
		telemetry.AttrAuditSchema.String(ev.Schema),
		telemetry.AttrAuditCategory.String(string(ev.Category)),
		telemetry.AttrAuditAction.String(ev.Action),
		telemetry.AttrOutcome.String(string(ev.Outcome)),
	}
	if ev.Actor != "" {
		attrs = append(attrs, telemetry.AttrAuditActor.String(ev.Actor))
	}
	if ev.RunID != "" {
		attrs = append(attrs, telemetry.AttrRunID.String(ev.RunID))
	}
	if ev.BeadID != "" {
		attrs = append(attrs, telemetry.AttrBeadID.String(ev.BeadID))
	}
	if ev.Harness != "" {
		attrs = append(attrs, telemetry.AttrHarnessName.String(ev.Harness))
	}
	if ev.Provider != "" {
		attrs = append(attrs, telemetry.AttrUsageProvider.String(ev.Provider))
	}
	if ev.Reason != "" {
		attrs = append(attrs, telemetry.AttrFleetReason.String(ev.Reason))
	}
	if ev.Detail != "" {
		attrs = append(attrs, attribute.String("lotan.audit.detail", ev.Detail))
	}
	if len(ev.Fields) > 0 {
		keys := make([]string, 0, len(ev.Fields))
		for k := range ev.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if tok, ok := telemetry.SafeToken(k); ok {
				attrs = append(attrs, fieldLogKV("lotan.audit.field."+tok, ev.Fields[k]))
			}
		}
	}
	r.AddAttributes(attrs...)
	p.Logger().Emit(ctx, r)
}

func fieldLogKV(key string, v any) attribute.KeyValue {
	switch x := v.(type) {
	case string:
		return attribute.String(key, x)
	case bool:
		return attribute.Bool(key, x)
	case int:
		return attribute.Int(key, x)
	case int64:
		return attribute.Int64(key, x)
	case float64:
		return attribute.Float64(key, x)
	default:
		return attribute.String(key, sanitizeString(fmt.Sprint(x), maxDetailBytes))
	}
}
