// Package journalotel mirrors every journal append as a correlated OpenTelemetry log
// record and emits scheduler WARN records (tick errors, notify messages).
package journalotel

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/term"
)

type cacheEntry struct {
	session telemetry.Session
	ok      bool  // false = journal read and no session found
	lastSeq int64 // highest record Seq this entry has seen
}

type bridge struct {
	p     *telemetry.Providers
	mu    sync.Mutex
	cache map[string]cacheEntry
}

// Install mirrors every subsequent journal append made by this process as one log record
// on p's logger. nil or disabled p removes the observer.
func Install(p *telemetry.Providers) {
	if p == nil || !p.Enabled() {
		journal.SetObserver(nil)
		return
	}
	b := &bridge{p: p, cache: map[string]cacheEntry{}}
	journal.SetObserver(b.observe)
}

func (b *bridge) observe(path string, record events.Event) {
	session, ok := b.sessionFor(path, record)
	ctx := context.Background()
	if ok {
		ctx = trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: session.TraceID, SpanID: session.RunSpanID, TraceFlags: trace.FlagsSampled}))
	}
	var r log.Record
	if ts, ok := events.ParseTS(record.TS); ok {
		r.SetTimestamp(ts)
	}
	r.SetSeverity(log.SeverityInfo)
	r.SetSeverityText("INFO")
	r.SetBody(attribute.StringValue(record.Event))
	r.AddAttributes(
		telemetry.AttrJournalSeq.Int64(record.Seq),
		telemetry.AttrJournalActor.String(actorName(record)),
		telemetry.AttrJournalEvent.String(record.Event),
		telemetry.AttrRunID.String(record.Run),
		telemetry.AttrBeadID.String(beadID(record)),
	)
	if record.Event == events.RunSummary {
		r.AddAttributes(telemetry.RunSummaryAttrs(record.Data)...)
	} else {
		r.AddAttributes(telemetry.JournalDataAttrs(record.Data)...)
	}
	b.p.Logger().Emit(ctx, r)
}

// beadID is the data bead when SafeToken accepts it, else the run id: a free-form bead
// string never becomes lotan.bead.id. This is stricter than JournalDataAttrs, which only
// length-bounds the allowlisted "bead" key.
func beadID(record events.Event) string {
	if s, ok := record.Data["bead"].(string); ok {
		if tok, ok := telemetry.SafeToken(s); ok {
			return tok
		}
	}
	return record.Run
}

// unknownActor stands in for an actor SafeToken rejects (caller-supplied via worker.Ask/Answer).
const unknownActor = "unknown"

func actorName(record events.Event) string {
	if tok, ok := telemetry.SafeToken(record.Actor); ok {
		return tok
	}
	return unknownActor
}

func (b *bridge) sessionFor(path string, record events.Event) (telemetry.Session, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	opening := record.Event == events.RunClaimed || record.Event == events.RunRevived
	if opening {
		if s, ok := telemetry.SessionFromRecords([]events.Event{record}); ok {
			b.cache[path] = cacheEntry{session: s, ok: true, lastSeq: record.Seq}
			return s, true
		}
		delete(b.cache, path) // opening without a valid trace_id: fall through to a re-read
	}
	e, hit := b.cache[path]
	// A3 successor: a hit requires the very next Seq. Seq <= lastSeq means the journal was
	// replaced; Seq > lastSeq+1 means another process appended in between (a foreign
	// run.claimed/run.revived this cache never saw), so re-read once to pick up its session.
	if hit && record.Seq != e.lastSeq+1 {
		hit = false
	}
	if !hit {
		records, err := journal.Read(path)
		if err != nil {
			records = nil // a read failure means "no session"
		}
		s, ok := telemetry.SessionFromRecords(records)
		e = cacheEntry{session: s, ok: ok}
	}
	if record.Seq > e.lastSeq {
		e.lastSeq = record.Seq
	}
	if record.Event == events.RunArchived {
		// scheduler/release.go appends run.archived right before archive.Move: this is
		// the run's last record, so drop the entry to bound the cache to live runs.
		delete(b.cache, path)
	} else {
		b.cache[path] = e
	}
	return e.session, e.ok
}

// LogTickErrors emits one scrubbed WARN per error, correlated to ctx. nil p is a no-op.
// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
func LogTickErrors(ctx context.Context, p *telemetry.Providers, _ string, errs []string) {
	for _, e := range errs {
		warn(ctx, p, e)
	}
}

// LogNotify emits one scrubbed WARN for message. nil p is a no-op.
// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
func LogNotify(ctx context.Context, p *telemetry.Providers, _ string, message string) {
	warn(ctx, p, message)
}

// ScrubText applies the WARN-body scrub (controls dropped, URL userinfo redacted, capped)
// to s, for exported text that is not a log body (the tick span's error status).
func ScrubText(s string) string { return scrubWarnBody(s) }

// maxWarnBody caps the exported WARN body in runes.
const maxWarnBody = 512

// userinfoRE matches the scheme://user:pass@ prefix of a URL so the credentials can be redacted.
var userinfoRE = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)[^/\s@]*@`)

// scrubWarnBody drops control characters, redacts URL userinfo and caps the length, because
// tick errors can embed process.CommandFailed text (argv, stderr, remote URLs) that must not
// ship verbatim to the OTLP collector. Controls go first so deleting one cannot rejoin a
// credential the pattern skipped (a \n or \t inside userinfo stops [^/\s@]); redaction runs
// before the cap so a truncation cannot split a credential away from the pattern.
func scrubWarnBody(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	s = userinfoRE.ReplaceAllString(s, "${1}[REDACTED]@")
	return term.Head(s, maxWarnBody)
}

func warn(ctx context.Context, p *telemetry.Providers, body string, attrs ...attribute.KeyValue) {
	if p == nil {
		return
	}
	var r log.Record
	r.SetTimestamp(time.Now())
	r.SetSeverity(log.SeverityWarn)
	r.SetSeverityText("WARN")
	r.SetBody(attribute.StringValue(scrubWarnBody(body)))
	r.AddAttributes(attrs...)
	p.Logger().Emit(ctx, r)
}
