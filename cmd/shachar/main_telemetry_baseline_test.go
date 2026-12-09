package main

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/telemetry"
)

// pbField is one field of a protobuf message: data for length-delimited
// fields, fixed for varint and fixed-width ones.
type pbField struct {
	num   uint64
	data  []byte
	fixed uint64
}

// pbFields is a minimal protobuf decoder, so the test needs no protobuf module.
func pbFields(b []byte) ([]pbField, error) {
	var out []pbField
	varint := func() (uint64, error) {
		var v uint64
		for i := 0; i < len(b) && i < 10; i++ {
			v |= uint64(b[i]&0x7f) << (7 * i)
			if b[i] < 0x80 {
				b = b[i+1:]
				return v, nil
			}
		}
		return 0, errors.New("truncated varint")
	}
	for len(b) > 0 {
		tag, err := varint()
		if err != nil {
			return nil, err
		}
		f := pbField{num: tag >> 3}
		switch tag & 7 {
		case 0:
			f.fixed, err = varint()
			if err != nil {
				return nil, err
			}
		case 1:
			if len(b) < 8 {
				return nil, errors.New("truncated fixed64")
			}
			f.fixed, b = binary.LittleEndian.Uint64(b), b[8:]
		case 5:
			if len(b) < 4 {
				return nil, errors.New("truncated fixed32")
			}
			f.fixed, b = uint64(binary.LittleEndian.Uint32(b)), b[4:]
		case 2:
			l, err := varint()
			if err != nil {
				return nil, err
			}
			if uint64(len(b)) < l {
				return nil, errors.New("truncated length-delimited field")
			}
			f.data, b = b[:l], b[l:]
		default:
			return nil, errors.New("unsupported wire type")
		}
		out = append(out, f)
	}
	return out, nil
}

// pbChildren returns the length-delimited num-field payloads of every msg.
func pbChildren(msgs [][]byte, num uint64) ([][]byte, error) {
	var out [][]byte
	for _, m := range msgs {
		fs, err := pbFields(m)
		if err != nil {
			return nil, err
		}
		for _, f := range fs {
			if f.num == num && f.data != nil {
				out = append(out, f.data)
			}
		}
	}
	return out, nil
}

// runDurationPoint is the count and sum of one tevel.run.duration data point.
type runDurationPoint struct {
	count uint64
	sum   float64
}

// runDurationPoints decodes an ExportMetricsServiceRequest body into the
// (count, sum) of every tevel.run.duration histogram point in it.
func runDurationPoints(body []byte) ([]runDurationPoint, error) {
	var pts []runDurationPoint
	rms, err := pbChildren([][]byte{body}, 1)
	if err != nil {
		return nil, err
	}
	sms, err := pbChildren(rms, 2)
	if err != nil {
		return nil, err
	}
	ms, err := pbChildren(sms, 2)
	if err != nil {
		return nil, err
	}
	for _, m := range ms {
		fs, err := pbFields(m)
		if err != nil {
			return nil, err
		}
		var isRun bool
		for _, f := range fs {
			isRun = isRun || (f.num == 1 && string(f.data) == telemetry.MetricRunDuration)
		}
		if !isRun {
			continue
		}
		hists, err := pbChildren([][]byte{m}, 9)
		if err != nil {
			return nil, err
		}
		dps, err := pbChildren(hists, 1)
		if err != nil {
			return nil, err
		}
		for _, dp := range dps {
			dfs, err := pbFields(dp)
			if err != nil {
				return nil, err
			}
			var pt runDurationPoint // absent count and sum mean 0
			for _, f := range dfs {
				switch f.num {
				case 4:
					pt.count = f.fixed
				case 5:
					pt.sum = math.Float64frombits(f.fixed)
				}
			}
			pts = append(pts, pt)
		}
	}
	return pts, nil
}

// TestForceFlushTelemetryExportsZeroThenRealRunDuration proves the reload
// pre-exec flush alone (no Shutdown) puts the zero baseline and then the real
// tevel.run.duration point on the wire of the real OTLP/HTTP exporter chain.
func TestForceFlushTelemetryExportsZeroThenRealRunDuration(t *testing.T) {
	mainTelemetryClearEnv(t)
	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rd io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			rd = gz
		}
		b, err := io.ReadAll(rd)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.URL.Path == "/v1/metrics" {
			mu.Lock()
			bodies = append(bodies, b)
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", srv.URL+"/v1/metrics")
	p, err := telemetry.Install(context.Background(),
		telemetry.Options{Mode: telemetry.ShortLived, ServiceName: telemetryServiceName, Version: "test"})
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	hist, err := p.Meter().Float64Histogram(telemetry.MetricRunDuration, metric.WithUnit("s"))
	if err != nil {
		t.Fatal(err)
	}
	hist.Record(context.Background(), 2.5)

	forceFlushTelemetry(p)

	mu.Lock()
	defer mu.Unlock()
	var got []runDurationPoint
	for i, body := range bodies {
		pts, err := runDurationPoints(body)
		if err != nil {
			t.Fatalf("decode body %d: %v", i, err)
		}
		got = append(got, pts...)
	}
	want := []runDurationPoint{{0, 0}, {1, 2.5}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("tevel.run.duration points after forceFlushTelemetry = %+v, want %+v", got, want)
	}
}
