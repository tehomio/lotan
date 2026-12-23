package config

import (
	"reflect"
	"testing"
	"time"
)

func TestSupervisorDefectsDefaultsAreDisabledWithDesignBounds(t *testing.T) {
	d := mustLoad(t, "").Supervisor.Defects
	if !reflect.DeepEqual(d, DefaultSupervisorDefects()) || d.Enabled {
		t.Fatalf("defaults = %+v", d)
	}
	if d.PollIntervalDuration() != time.Minute || d.StormWindowDuration() != 5*time.Minute ||
		d.StormCooldownDuration() != 30*time.Minute || d.RecurrenceWindowDuration() != 168*time.Hour {
		t.Fatalf("default durations = %+v", d)
	}
}

func TestSupervisorDefectsPerRepoOverridePreservesGlobalFields(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.defects]\nenabled = true\nstorm_threshold = 20\ndrain_mode = \"ask\"\n")
	writeHomeLayer(t, repo, "[supervisor.defects]\nmax_open_defects_per_repo = 2\npoll_interval = \"30s\"\nmax_drain_priority = 1\n")
	d := mustLoadFrom(t, repo).Supervisor.Defects
	if !d.Enabled || d.StormThreshold != 20 || d.DrainMode != "ask" || d.MaxOpenDefectsPerRepo != 2 ||
		d.PollIntervalDuration() != 30*time.Second || d.MaxDrainPriority == nil || *d.MaxDrainPriority != 1 ||
		d.MaxDailyAutoPRsPerRepo != 3 {
		t.Fatalf("layered defects = %+v", d)
	}
}

func TestSupervisorDefectsInvalidValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"poll_interval = \"10s\"", "supervisor.defects.poll_interval"},
		{"poll_interval = \"2h\"", "supervisor.defects.poll_interval"},
		{"poll_interval = \"soon\"", "supervisor.defects.poll_interval"},
		{"storm_window = \"30s\"", "supervisor.defects.storm_window"},
		{"storm_cooldown = \"25h\"", "supervisor.defects.storm_cooldown"},
		{"recurrence_window = \"721h\"", "supervisor.defects.recurrence_window"},
		{"retention_days = 6", "supervisor.defects.retention_days"},
		{"retention_days = 366", "supervisor.defects.retention_days"},
		{"max_open_defects_per_repo = 0", "supervisor.defects.max_open_defects_per_repo"},
		{"max_open_defects_per_repo = 21", "supervisor.defects.max_open_defects_per_repo"},
		{"max_daily_auto_prs_per_repo = 11", "supervisor.defects.max_daily_auto_prs_per_repo"},
		{"storm_threshold = 2", "supervisor.defects.storm_threshold"},
		{"storm_threshold = 101", "supervisor.defects.storm_threshold"},
		{"max_fix_attempts = 6", "supervisor.defects.max_fix_attempts"},
		{"drain_mode = \"yolo\"", "supervisor.defects.drain_mode"},
		{"max_drain_priority = 5", "supervisor.defects.max_drain_priority"},
		{"bogus = 1", "supervisor.defects.bogus"},
	} {
		body := "[supervisor.defects]\n" + tc.body + "\n"
		_, err := loadLocal(t, body)
		requireRefusalNaming(t, body, err, tc.key)
	}
}

func TestCommittedSupervisorDefectsIsRefused(t *testing.T) {
	isolateEnv(t)
	for key, body := range map[string]string{
		"supervisor.defects.enabled":         "[supervisor.defects]\nenabled = true\n",
		"supervisor.defects.storm_threshold": "supervisor.defects.storm_threshold = 50\n",
	} {
		_, path, err := loadLayer(t, NeutralConfigRelPath, body)
		requireRefusalNaming(t, body, err, path, key, LocalLayerName)
	}
}
