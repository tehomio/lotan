package audit_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Fleet audit record redaction and bounds
func TestSanitizeRedactsSecretsAndStripsControlRunes(t *testing.T) {
	raw := audit.Event{
		Category: audit.CategoryWorker,
		Action:   "worker.retry\ninjected",
		Outcome:  audit.OutcomeRetried,
		Detail:   "Bearer super-secret-tok\napi_key=sk-1234567890abcdef\r\nhttps://user:pass@example.com/repo",
		Fields: map[string]any{
			"token":    "raw-token-value",
			"password": "my-password",
			"note":     "ghp_1234567890abcdef",
		},
	}

	got := audit.Sanitize(raw)
	if got.Schema != audit.Schema {
		t.Fatalf("Schema = %q, want %q", got.Schema, audit.Schema)
	}
	if strings.ContainsAny(got.Action, "\r\n") {
		t.Errorf("Action retained newline: %q", got.Action)
	}
	for _, secret := range []string{"super-secret-tok", "sk-1234567890abcdef", "pass@", "raw-token-value", "my-password", "ghp_1234567890abcdef"} {
		if strings.Contains(got.Detail, secret) {
			t.Errorf("Detail leaked secret %q: %q", secret, got.Detail)
		}
		b, _ := json.Marshal(got.Fields)
		if strings.Contains(string(b), secret) {
			t.Errorf("Fields leaked secret %q: %s", secret, string(b))
		}
	}
	if got.Fields["token"] != redact.Placeholder {
		t.Errorf("Fields[token] = %v, want %q", got.Fields["token"], redact.Placeholder)
	}
	if got.Fields["password"] != redact.Placeholder {
		t.Errorf("Fields[password] = %v, want %q", got.Fields["password"], redact.Placeholder)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Structured fleet audit log records (lotan.fleet.audit/v1)
func TestOTelSinkExportsSeverityAndStructuredAttributes(t *testing.T) {
	rec := telemetrytest.Install(t)
	ctx := context.Background()

	audit.Record(ctx, audit.Event{
		Category: audit.CategoryHarness,
		Action:   "harness.select",
		Outcome:  audit.OutcomeOK,
		Harness:  "agy",
		Provider: "agy-gemini",
		Reason:   "provider_headroom",
	})
	audit.Record(ctx, audit.Event{
		Category: audit.CategoryThrottle,
		Action:   "throttle.admit",
		Outcome:  audit.OutcomeDenied,
		Reason:   "api_budget",
		Detail:   "Bearer secret-xyz-999",
	})
	audit.Record(ctx, audit.Event{
		Category: audit.CategoryWorker,
		Action:   "worker.retry.failed",
		Outcome:  audit.OutcomeFailed,
		Harness:  "agy",
		Reason:   "auth",
		Fields:   map[string]any{"attempts": 1},
	})

	recs := rec.Logs.Records()
	if len(recs) != 3 {
		t.Fatalf("exported %d log records, want 3", len(recs))
	}
	wantSev := []log.Severity{log.SeverityInfo, log.SeverityWarn, log.SeverityError}
	for i, want := range wantSev {
		if recs[i].Severity() != want {
			t.Errorf("record[%d] severity = %v, want %v", i, recs[i].Severity(), want)
		}
	}
	if got := recs[0].Body().AsString(); got != "audit.harness.select" {
		t.Errorf("record[0] body = %q, want audit.harness.select", got)
	}
	var detail string
	recs[1].WalkAttributes(func(kv attribute.KeyValue) bool {
		if kv.Key == "lotan.audit.detail" {
			detail = kv.Value.AsString()
		}
		return true
	})
	if strings.Contains(detail, "secret-xyz-999") {
		t.Errorf("OTel audit detail leaked secret: %q", detail)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Structured fleet audit log records (lotan.fleet.audit/v1)
func TestFileSinkPrivateNDJSONRotationAndSymlinkRefusal(t *testing.T) {
	dir := t.TempDir()

	// Symlink refusal.
	target := filepath.Join(dir, "target.jsonl")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "audit-link.jsonl")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := audit.OpenFileSink(link, 1024); err == nil {
		t.Fatal("OpenFileSink accepted a symlink, want error")
	}

	// Private file creation, NDJSON write, and single rotation.
	path := filepath.Join(dir, "fleet-audit.jsonl")
	sink, err := audit.OpenFileSink(path, 220)
	if err != nil {
		t.Fatalf("OpenFileSink: %v", err)
	}
	defer func() { _ = sink.Close() }()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %04o, want 0600", info.Mode().Perm())
	}

	fixed := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	logger := audit.NewLogger(sink, func() time.Time { return fixed })
	for i := range 3 {
		logger.Record(context.Background(), audit.Event{
			Category: audit.CategoryFleet,
			Action:   "fleet.spawn",
			Outcome:  audit.OutcomeOK,
			RunID:    "run-1",
			Detail:   "Bearer secret-in-file-sink",
			Fields:   map[string]any{"seq": i},
		})
	}
	if err := sink.Close(); err != nil {
		t.Fatal(err)
	}

	rotated, err := os.ReadFile(path + ".1")
	if err != nil {
		t.Fatalf("expected rotated file %s.1: %v", path, err)
	}
	active, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read active file: %v", err)
	}
	combined := string(rotated) + string(active)
	if strings.Contains(combined, "secret-in-file-sink") {
		t.Errorf("audit file leaked secret: %s", combined)
	}
	lines := strings.Split(strings.TrimSpace(combined), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected >= 2 NDJSON lines across active + rotated, got %d", len(lines))
	}
	var decoded audit.Event
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil {
		t.Fatalf("unmarshal NDJSON line: %v", err)
	}
	if decoded.Schema != audit.Schema || decoded.Action != "fleet.spawn" {
		t.Errorf("decoded = %+v, want schema=%s action=fleet.spawn", decoded, audit.Schema)
	}
}
