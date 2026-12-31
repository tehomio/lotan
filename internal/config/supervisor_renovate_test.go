package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.renovate]` schema, defaults, and trust boundary
func TestSupervisorRenovateDefaults(t *testing.T) {
	got := mustLoad(t, "").Supervisor.Renovate
	want := SupervisorRenovate{
		PollIntervalMinutes: 15, MergeMethod: "squash", MaxFixAttempts: 2,
		Authors: StringList{"renovate[bot]"}, Labels: StringList{},
	}
	if !reflect.DeepEqual(got, want) || got.Labels == nil {
		t.Fatalf("Supervisor.Renovate = %#v, want %#v", got, want)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.renovate]` schema, defaults, and trust boundary
func TestSupervisorRenovatePerRepoOverridePreservesGlobalFields(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.renovate]\nenabled = true\npoll_interval_minutes = 30\nauthors = [\"bot-a\"]\n")
	writeHomeLayer(t, repo, "[supervisor.renovate]\nauto_merge_majors = true\nlabels = [\"deps\"]\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	want := SupervisorRenovate{
		Enabled: true, PollIntervalMinutes: 30, AutoMergeMajors: true, MergeMethod: "squash",
		MaxFixAttempts: 2, Authors: StringList{"bot-a"}, Labels: StringList{"deps"},
	}
	if got := cfg.Supervisor.Renovate; !reflect.DeepEqual(got, want) {
		t.Fatalf("Supervisor.Renovate = %#v, want %#v", got, want)
	}
	writeHomeLayer(t, repo, "[supervisor.renovate]\nenabled = false\n")
	if cfg, err = Load(repo, ""); err != nil || cfg.Supervisor.Renovate.Enabled || cfg.Supervisor.Renovate.PollIntervalMinutes != 30 {
		t.Fatalf("per-repo enabled=false: %+v, %v; want disabled with the global poll interval kept", cfg.Supervisor.Renovate, err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Local-only `[supervisor.renovate]` schema, defaults, and trust boundary
func TestSupervisorRenovateInvalidValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"poll_interval_minutes = 0", "supervisor.renovate.poll_interval_minutes"},
		{"poll_interval_minutes = 1441", "supervisor.renovate.poll_interval_minutes"},
		{"merge_method = \"fast-forward\"", "supervisor.renovate.merge_method"},
		{"max_fix_attempts = -1", "supervisor.renovate.max_fix_attempts"},
		{"max_fix_attempts = 11", "supervisor.renovate.max_fix_attempts"},
		{"authors = []", "supervisor.renovate.authors"},
		{"authors = [\"\"]", "supervisor.renovate.authors"},
		{"authors = [\"a b\"]", "supervisor.renovate.authors"},
		{"authors = [\"a\\u0007b\"]", "supervisor.renovate.authors"},
		{"labels = [\"\"]", "supervisor.renovate.labels"},
		{"labels = [\"a\\u0007b\"]", "supervisor.renovate.labels"},
		{"enabld = true", "supervisor.renovate.enabld"},
	} {
		body := "[supervisor.renovate]\n" + tc.body + "\n"
		_, err := loadLocal(t, body)
		requireRefusalNaming(t, body, err, tc.key)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Standalone user-global Renovate loader
func TestLoadSupervisorRenovate(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantErr string
		want                SupervisorRenovate
	}{
		{name: "missing file is the default", want: DefaultSupervisorRenovate()},
		{name: "other tables are ignored", body: "[server]\nenabled = true\n", want: DefaultSupervisorRenovate()},
		{name: "partial table keeps defaults", body: "[supervisor.renovate]\nenabled = true\nmerge_method = \"rebase\"\n",
			want: func() SupervisorRenovate {
				d := DefaultSupervisorRenovate()
				d.Enabled, d.MergeMethod = true, "rebase"
				return d
			}()},
		{name: "sibling alerts table tolerated", body: "[supervisor.alerts]\nwhatever = 1\n[supervisor.renovate]\nenabled = true\n",
			want: func() SupervisorRenovate { d := DefaultSupervisorRenovate(); d.Enabled = true; return d }()},
		{name: "unknown key refused", body: "[supervisor.renovate]\nenabld = true\n", wantErr: `unknown key "supervisor.renovate.enabld"`},
		{name: "invalid value refused", body: "[supervisor.renovate]\nmerge_method = \"hostile\"\n", wantErr: "supervisor.renovate.merge_method"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadSupervisorRenovate(writeServerConfig(t, tc.body))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), "hostile") {
					t.Errorf("error echoes the value: %v", err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("LoadSupervisorRenovate = %#v, %v; want %#v", got, err, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/supervisor-and-server/spec.md#Standalone user-global Renovate loader
func TestLoadSupervisorRenovateRefusesAnUnprivateFile(t *testing.T) {
	home := writeServerConfig(t, "[supervisor.renovate]\nenabled = true\n")
	if err := os.Chmod(ServerConfigPath(home), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSupervisorRenovate(home); err == nil {
		t.Fatal("a group/world-readable user-global config was accepted")
	}
}
