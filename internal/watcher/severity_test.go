package watcher_test

import (
	"context"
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
		texts    []string
		evidence map[string]any
		evJSON   string
		want     watcher.Severity
	}{
		{name: "ProxmoxSmart warning", base: watcher.SeveritySev3, texts: []string{"ProxmoxSmartWarning"}, want: watcher.SeveritySev1},
		{name: "TruenasPoolUnhealthy", base: watcher.SeveritySev2, texts: []string{"TruenasPoolUnhealthy"}, want: watcher.SeveritySev1},
		{name: "TruenasScrubErrors", base: watcher.SeveritySev3, texts: []string{"TruenasScrubErrors"}, want: watcher.SeveritySev1},
		{name: "TruenasCriticalAlerts", base: watcher.SeveritySev3, texts: []string{"TruenasCriticalAlerts"}, want: watcher.SeveritySev1},
		{name: "PbsBackupStale", base: watcher.SeveritySev3, texts: []string{"PbsBackupStale"}, want: watcher.SeveritySev1},
		{name: "PbsVerifyFailed", base: watcher.SeveritySev2, texts: []string{"PbsVerifyFailed"}, want: watcher.SeveritySev1},
		{name: "at_risk redundancy in evidence", base: watcher.SeveritySev3, evidence: map[string]any{"at_risk": []string{"redundancy"}}, want: watcher.SeveritySev1},
		{name: "at_risk data in evidence JSON", base: watcher.SeveritySev2, evJSON: `{"at_risk":"redundancy/data"}`, want: watcher.SeveritySev1},
		{name: "ordinary non-storage warning stays base", base: watcher.SeveritySev3, texts: []string{"api_latency", "PBS datastore usage above 90%"}, want: watcher.SeveritySev3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := watcher.ClassifySeverity(tc.base, tc.texts, tc.evidence, tc.evJSON); got != tc.want {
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
			Summary:  "TruenasCriticalAlerts: pool tank degraded",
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
