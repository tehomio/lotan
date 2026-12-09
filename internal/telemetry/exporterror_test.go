package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// exportErrorMarker stands in for collector-controlled bytes.
const exportErrorMarker = "MARKER-COLLECTOR-BODY"

// resetExportErrorHandler re-arms the once-per-process error handler and its
// one-line budget for this test, and again for later tests when it ends.
func resetExportErrorHandler(t *testing.T) {
	t.Helper()
	errorHandlerOnce, exportErrorOnce = sync.Once{}, sync.Once{}
	t.Cleanup(func() { errorHandlerOnce, exportErrorOnce = sync.Once{}, sync.Once{} })
}

// TestExportFailureLineOmitsTheCollectorResponseBody drives a real failed
// export (the batch processors' short schedule delay makes them export before
// Shutdown) against a collector that answers a non-retryable (400) or a
// retryable (503) error status with a marker body, and checks the single
// stderr line names the failure but not the body.
func TestExportFailureLineOmitsTheCollectorResponseBody(t *testing.T) {
	cases := []struct {
		name   string
		status int
		want   string
	}{
		{"non-retryable 400", http.StatusBadRequest, "400 Bad Request"},
		{"retryable 503", http.StatusServiceUnavailable, "retry-able request failure"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, hits := failedExportStderr(t, c.status)
			// Fixture honesty: the collector was reached and the line was printed.
			if hits == 0 {
				t.Fatal("collector received no export")
			}
			if !strings.Contains(got, "shachar: telemetry export failed: ") || !strings.Contains(got, c.want) {
				t.Fatalf("stderr = %q, want an export-failed line naming %q", got, c.want)
			}
			if strings.Contains(got, exportErrorMarker) {
				t.Fatalf("stderr echoes the collector's response body: %q", got)
			}
		})
	}
}

// failedExportStderr installs ShortLived telemetry against a fake collector
// answering status with a marker body, emits on every signal, and returns
// what reached stderr once the export-failed line appears (or after 5s) and
// how many requests the collector received.
func failedExportStderr(t *testing.T, status int) (string, int) {
	t.Helper()
	buf := isolate(t)
	resetExportErrorHandler(t)
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(exportErrorMarker + "\nsecond line"))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "10")
	t.Setenv("OTEL_BLRP_SCHEDULE_DELAY", "10")

	p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	emitAll(t, p)

	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(buf.String(), "telemetry export failed") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	return buf.String(), hits
}

func TestTrimExportError(t *testing.T) {
	long := "failed to send to http://h/v1/traces: 500 " + strings.Repeat("x", 1000)
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"body dropped", errString("failed to send to http://h/v1/traces: 400 Bad Request (body: " + exportErrorMarker + ")"),
			"failed to send to http://h/v1/traces: 400 Bad Request"},
		{"retryable body dropped", errString("max retry time elapsed: retry-able request failure: body: " + exportErrorMarker),
			"max retry time elapsed: retry-able request failure"},
		{"partial success message dropped", errString("OTLP partial success: " + exportErrorMarker + " (3 spans rejected)"),
			"OTLP partial success"},
		{"no body kept", errString("context deadline exceeded"), "context deadline exceeded"},
		{"first line only", errString("first\nsecond " + exportErrorMarker), "first"},
		{"length capped", errString(long), long[:maxExportErrorLen] + "…"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := trimExportError(c.err); got != c.want {
				t.Fatalf("trimExportError = %q, want %q", got, c.want)
			}
		})
	}
}

type errString string

func (e errString) Error() string { return string(e) }
