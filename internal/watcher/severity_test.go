package watcher_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/watcher"
)

func TestClassifySeverityPromotesStorageAndBackupFaultsToSev1(t *testing.T) {
	for _, tc := range []struct {
		name     string
		base     watcher.Severity
		evidence map[string]any
		evJSON   string
		want     watcher.Severity
	}{
		{name: "top-level alertname", base: watcher.SeveritySev3, evidence: map[string]any{"alertname": "ProxmoxSmartWarning"}, want: watcher.SeveritySev1},
		{name: "top-level alert_name", base: watcher.SeveritySev3, evidence: map[string]any{"alert_name": "PbsBackupStale"}, want: watcher.SeveritySev1},
		{name: "labels map[string]any", base: watcher.SeveritySev2, evidence: map[string]any{"labels": map[string]any{"alertname": "TruenasPoolUnhealthy"}}, want: watcher.SeveritySev1},
		{name: "labels map[string]string", base: watcher.SeveritySev2, evidence: map[string]any{"labels": map[string]string{"alert_name": "PbsVerifyFailed"}}, want: watcher.SeveritySev1},
		{name: "alert.title", base: watcher.SeveritySev3, evidence: map[string]any{"alert": map[string]any{"title": "TruenasScrubErrors"}}, want: watcher.SeveritySev1},
		{name: "breaches[].title", base: watcher.SeveritySev3, evidence: map[string]any{"breaches": []any{map[string]any{"title": "TruenasCriticalAlerts"}}}, want: watcher.SeveritySev1},
		{name: "breaches[].labels.alertname", base: watcher.SeveritySev3, evidence: map[string]any{"breaches": []any{map[string]any{"labels": map[string]any{"alertname": "ProxmoxSmartWarning"}}}}, want: watcher.SeveritySev1},
		{name: "breaches []MetricSample labels", base: watcher.SeveritySev3, evidence: map[string]any{"breaches": []watcher.MetricSample{{Labels: map[string]string{"alertname": "PbsBackupStale"}}}}, want: watcher.SeveritySev1},
		{name: "TrueNASCriticalAlerts vendor casing", base: watcher.SeveritySev3, evidence: map[string]any{"alertname": "TrueNASCriticalAlerts"}, want: watcher.SeveritySev1},
		{name: "at_risk redundancy in evidence", base: watcher.SeveritySev3, evidence: map[string]any{"at_risk": []string{"redundancy"}}, want: watcher.SeveritySev1},
		{name: "at_risk data in evidence JSON", base: watcher.SeveritySev2, evJSON: `{"at_risk":"redundancy/data"}`, want: watcher.SeveritySev1},
		{name: "at_risk data_loss token matches", base: watcher.SeveritySev3, evidence: map[string]any{"at_risk": "data_loss"}, want: watcher.SeveritySev1},
		{name: "at_risk metadata stays base", base: watcher.SeveritySev3, evidence: map[string]any{"at_risk": "metadata"}, want: watcher.SeveritySev3},
		{name: "at_risk database stays base", base: watcher.SeveritySev2, evJSON: `{"at_risk":"database"}`, want: watcher.SeveritySev2},
		{name: "ordinary non-storage warning stays base", base: watcher.SeveritySev3, evidence: map[string]any{"alert": map[string]any{"title": "PBS datastore usage above 90%"}}, want: watcher.SeveritySev3},
		{name: "top-level evidence title does not promote", base: watcher.SeveritySev3, evidence: map[string]any{"title": "Backup Server - Login failed"}, want: watcher.SeveritySev3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := watcher.ClassifySeverity(tc.base, tc.evidence, tc.evJSON); got != tc.want {
				t.Fatalf("ClassifySeverity() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStandalonePromotesStorageFaultCheckToSev1(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatalf("hubstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	probe := &fakeProbePlugin{
		name:   "fake-probe",
		status: watcher.StatusFailing,
		result: &watcher.ProbeResult{
			Status:   watcher.StatusFailing,
			Severity: watcher.SeveritySev3,
			Summary:  "promql threshold breached",
			Evidence: map[string]any{
				"breaches": []any{
					map[string]any{"labels": map[string]any{"alertname": "TrueNASCriticalAlerts"}},
				},
			},
		},
	}
	reg := watcher.NewRegistry()
	if err := reg.Register(probe); err != nil {
		t.Fatalf("Register: %v", err)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	eng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
		Store: st,
		Reg:   reg,
		Config: watcher.StandaloneConfig{
			HubRepoID: "standalone",
			Checks: map[string]watcher.StandaloneCheckConfig{
				"truenas_alerts": {
					Enabled:          true,
					Service:          "truenas",
					Plugin:           "fake-probe",
					FailureThreshold: 1,
					Severity:         watcher.SeveritySev2,
				},
			},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewStandaloneEngine: %v", err)
	}

	rep, err := eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(rep.Checks) != 1 || rep.Checks[0].Severity != string(watcher.SeveritySev1) {
		t.Fatalf("check report = %+v, want sev1", rep.Checks)
	}
	inc, err := st.GetIncidentByFingerprint(ctx, "standalone", "check:truenas_alerts")
	if err != nil {
		t.Fatalf("GetIncidentByFingerprint: %v", err)
	}
	if inc.Severity != string(watcher.SeveritySev1) {
		t.Fatalf("incident severity = %q, want %q", inc.Severity, watcher.SeveritySev1)
	}
}

func TestStandaloneDoesNotPromoteFreeFormNamesOrProbeErrors(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatalf("hubstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	reg := watcher.NewRegistry()
	for _, p := range []*fakeProbePlugin{
		{
			name:   "http-500",
			status: watcher.StatusFailing,
			result: &watcher.ProbeResult{Status: watcher.StatusFailing, Severity: watcher.SeveritySev2, Summary: "HTTP 500"},
		},
		{
			name:   "ping-fail",
			status: watcher.StatusFailing,
			result: &watcher.ProbeResult{Status: watcher.StatusFailing, Severity: watcher.SeveritySev3, Summary: "ping failed"},
		},
		{
			name: "exec-err",
			err:  errors.New("exec: failed to start probe"),
		},
	} {
		if err := reg.Register(p); err != nil {
			t.Fatalf("Register %s: %v", p.name, err)
		}
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	eng, err := watcher.NewStandaloneEngine(watcher.StandaloneEngineOptions{
		Store: st,
		Reg:   reg,
		Config: watcher.StandaloneConfig{
			HubRepoID: "standalone",
			Checks: map[string]watcher.StandaloneCheckConfig{
				"backup-api":     {Enabled: true, Service: "backup-api", Plugin: "http-500", FailureThreshold: 1, Severity: watcher.SeveritySev2},
				"smart-home-hub": {Enabled: true, Service: "smart-home-hub", Plugin: "ping-fail", FailureThreshold: 1, Severity: watcher.SeveritySev3},
				"pbs-probe":      {Enabled: true, Service: "pbs", Plugin: "exec-err", FailureThreshold: 1, Severity: watcher.SeveritySev2},
			},
		},
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewStandaloneEngine: %v", err)
	}

	rep, err := eng.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	want := map[string]string{
		"backup-api":     string(watcher.SeveritySev2),
		"smart-home-hub": string(watcher.SeveritySev3),
		"pbs-probe":      string(watcher.SeveritySev2),
	}
	for _, chk := range rep.Checks {
		if chk.Severity != want[chk.CheckName] {
			t.Errorf("check %q severity = %q, want %q", chk.CheckName, chk.Severity, want[chk.CheckName])
		}
	}
}
