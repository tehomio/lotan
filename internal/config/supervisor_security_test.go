package config

import (
	"reflect"
	"testing"
)

func TestSupervisorSecurityDefaultsAndPerRepoOverride(t *testing.T) {
	if got := mustLoad(t, "").Supervisor.Security; got != DefaultSupervisorSecurity() {
		t.Fatalf("Supervisor.Security = %+v, want the defaults", got)
	}
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.security]\nenabled = true\nmin_severity = \"critical\"\naudit_interval_days = 14\n")
	writeHomeLayer(t, repo, "[supervisor.security]\naudit_enabled = true\nmax_open_beads = 5\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	want := DefaultSupervisorSecurity()
	want.Enabled, want.MinSeverity, want.AuditIntervalDays = true, "critical", 14
	want.AuditEnabled, want.MaxOpenBeads = true, 5
	if got := cfg.Supervisor.Security; !reflect.DeepEqual(got, want) {
		t.Fatalf("Supervisor.Security = %+v, want %+v", got, want)
	}
	if d, _ := LookupBuiltinSupervisorPlugin("security"); !d.Enabled(cfg.Supervisor) || !d.Active(cfg.Supervisor) {
		t.Error("an enabled [supervisor.security] must make the security plugin enabled and active")
	}
}

func TestSupervisorSecurityInvalidValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"poll_interval_minutes = 4", "supervisor.security.poll_interval_minutes"},
		{"poll_interval_minutes = 1441", "supervisor.security.poll_interval_minutes"},
		{"min_severity = \"info\"", "supervisor.security.min_severity"},
		{"max_open_beads = 0", "supervisor.security.max_open_beads"},
		{"max_open_beads = 21", "supervisor.security.max_open_beads"},
		{"merge_method = \"fast-forward\"", "supervisor.security.merge_method"},
		{"audit_interval_days = 0", "supervisor.security.audit_interval_days"},
		{"audit_interval_days = 91", "supervisor.security.audit_interval_days"},
		{"auto_rotate = true", "supervisor.security.auto_rotate"},
	} {
		body := "[supervisor.security]\n" + tc.body + "\n"
		_, err := loadLocal(t, body)
		requireRefusalNaming(t, body, err, tc.key)
	}
}

func TestSupervisorSecurityCommittedLayerIsRefused(t *testing.T) {
	mustRefuse(t, "[supervisor.security]\nenabled = true\n", "supervisor.security")
}
