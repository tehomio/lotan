package lifecycleconfig

import (
	"strings"
	"testing"
)

func TestResolveDevOpsRejectsOutOfBounds(t *testing.T) {
	tests := []struct {
		name, repo string
	}{
		{"p90 below p50", "[devops]\nci_wall_p50_seconds = 600\nci_wall_p90_seconds = 300\n"},
		{"workflow p90 below p50", "[devops.workflows.\"build\"]\nwall_p50_seconds = 60\nwall_p90_seconds = 30\n"},
		{"unknown key", "[devops]\nci_command = \"make\"\n"},
		{"too many suites", "[devops.suites]\n" + manySuites(33)},
		{"bad workflow name", "[devops.workflows.\"bad\\nname\"]\nwall_p50_seconds = 60\n"},
		{"default_branch with scheme", "[devops]\ndefault_branch = \"https://x/main\"\n"},
		{"default_branch with dotdot", "[devops]\ndefault_branch = \"a..b\"\n"},
		{"ratio below floor", "[devops]\nmin_cache_hit_ratio = 0.01\n"},
		{"integer as float seconds", "[devops]\nci_wall_p50_seconds = 1.5\n"},
		{"slo below floor", "[devops]\nmin_slo_compliance_ratio = 0.4\n"},
		{"nan ratio", "[devops]\nmin_cache_hit_ratio = nan\n"},
		{"inf ratio", "[devops]\nmin_cache_hit_ratio = inf\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := layeredFixture(t, "", tt.repo, "")
			if _, err := ResolveDevOpsLayered(opts); err == nil {
				t.Fatalf("ResolveDevOpsLayered accepted %q", tt.repo)
			}
		})
	}
}

func TestResolveDevOpsLayerPrecedence(t *testing.T) {
	opts := layeredFixture(t,
		"[devops]\nenabled = true\nci_wall_p50_seconds = 300\n[devops.workflows.\"build\"]\nwall_p50_seconds = 120\nqueue_p90_seconds = 60\n",
		"[devops]\nci_wall_p90_seconds = 900\ndefault_branch = \"epic/x\"\n[devops.workflows.\"build\"]\nwall_p50_seconds = 200\n",
		"[devops]\nci_wall_p50_seconds = 0\n")

	got, err := ResolveDevOpsLayered(opts)
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled != (Point[bool]{true, Global}) {
		t.Fatalf("enabled = %+v", got.Enabled)
	}
	if got.CIWallP50Seconds != (Point[int]{0, HomeLocal}) {
		t.Fatalf("p50 = %+v, want cleared by home-local", got.CIWallP50Seconds)
	}
	if got.CIWallP90Seconds != (Point[int]{900, Repo}) || got.DefaultBranch != (Point[string]{"epic/x", Repo}) {
		t.Fatalf("repo scalars = %+v / %+v", got.CIWallP90Seconds, got.DefaultBranch)
	}
	build := got.Workflows["build"]
	if build.Source != Repo || *build.Value.WallP50Seconds != 200 {
		t.Fatalf("build workflow = %+v, want repo-set p50", build)
	}
	if *build.Value.QueueP90Seconds != 60 {
		t.Fatalf("build workflow lost global queue_p90 key: %+v", build.Value)
	}
}

func TestParseDevOpsFromTOML(t *testing.T) {
	tests := []struct {
		name    string
		data    []byte
		wantErr bool
		check   func(t *testing.T, d DevOps)
	}{
		{
			name: "happy path ignores other tables",
			data: []byte("[quality_gates]\ntest = \"unused\"\n\n[devops]\nci_wall_p50_seconds = 300\nci_wall_p90_seconds = 900\n\n[devops.suites.\"unit\"]\nmax_duration_seconds = 120\n"),
			check: func(t *testing.T, d DevOps) {
				if d.CIWallP90Seconds.Value != 900 || d.CIWallP90Seconds.Source != Repo {
					t.Fatalf("p90 = %+v", d.CIWallP90Seconds)
				}
				if *d.Suites["unit"].Value.MaxDurationSeconds != 120 {
					t.Fatalf("suite = %+v", d.Suites["unit"])
				}
			},
		},
		{name: "absent table is the default", data: []byte("[quality_gates]\ntest = \"x\"\n"), check: func(t *testing.T, d DevOps) {
			if d.MinSLOComplianceRatio.Value != 0.95 || d.Enabled.Value {
				t.Fatalf("default = %+v", d)
			}
		}},
		{name: "oversize", data: []byte(strings.Repeat("#", maxDevOpsBytes+1)), wantErr: true},
		{name: "invalid TOML", data: []byte("[devops\n"), wantErr: true},
		{name: "devops string", data: []byte("devops = \"curl x\"\n"), wantErr: true},
		{name: "devops array of tables", data: []byte("[[devops]]\nenabled = true\n"), wantErr: true},
		{name: "invalid devops value", data: []byte("[devops]\nci_wall_p50_seconds = 0\nci_wall_p90_seconds = 20000\n"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseDevOpsFromTOML(tt.data)
			if tt.wantErr {
				if err == nil {
					t.Fatal("ParseDevOpsFromTOML accepted invalid input")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func manySuites(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString("[devops.suites.\"s")
		b.WriteString(strings.Repeat("x", i%3))
		b.WriteString(string(rune('a' + i%26)))
		b.WriteString(string(rune('a' + i/26)))
		b.WriteString("\"]\nmax_test_seconds = 5\n")
	}
	return b.String()
}
