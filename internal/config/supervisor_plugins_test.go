package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestSupervisorPluginDefaults(t *testing.T) {
	sup := mustLoad(t, "").Supervisor
	if sup.Closeout != (SupervisorCloseout{MaxRebaseRounds: 3, MaxFixRounds: 3, AutoCloseResearchEpics: true, ReleasePleaseWaitMins: 5}) ||
		sup.Deploy != (SupervisorDeploy{RequireApproval: true, Persona: "release-mechanic"}) ||
		sup.SelfRelease != (SupervisorSelfRelease{TagPrefix: "v"}) ||
		sup.Vault != (SupervisorVault{RenewIntervalMinutes: 10, EscalateInteractiveAuth: true}) ||
		sup.HostHygiene != (SupervisorHostHygiene{TmpDir: "/tmp", PrunePercent: 70, AlertPercent: 80, MinAgeMinutes: 120}) {
		t.Fatalf("defaults = %+v", sup)
	}
	if sup.Plugins == nil || len(sup.Plugins) != 0 {
		t.Fatalf("Plugins = %#v, want empty non-nil map", sup.Plugins)
	}
	builtins := BuiltinSupervisorPlugins()
	if len(builtins) != 7 {
		t.Fatalf("built-ins = %d, want 7", len(builtins))
	}
	for _, d := range builtins {
		if d.Enabled(sup) || d.Active(sup) {
			t.Errorf("%s is enabled or active by default", d.Name)
		}
	}
}

func TestBuiltinSupervisorPluginRegistry(t *testing.T) {
	var names []string
	for _, d := range BuiltinSupervisorPlugins() {
		names = append(names, d.Name)
	}
	want := []string{"alerts", "closeout", "deploy", "host_hygiene", "renovate", "self_release", "vault"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("names = %v, want %v", names, want)
	}
	for _, key := range []string{"self_release", "self-release"} {
		d, ok := LookupBuiltinSupervisorPlugin(key)
		if !ok || d.Name != "self_release" || d.CLIVerb != "self-release" ||
			d.SkillName != "lotan-supervisor-self-release" ||
			d.SkillRel != ".lotan/skills/lotan-supervisor-self-release.md" ||
			d.Schema != "lotan.supervisor.self-release/v1" || d.StateFile != nil {
			t.Errorf("Lookup(%q) = %+v, %v", key, d, ok)
		}
	}
	if d, _ := LookupBuiltinSupervisorPlugin("renovate"); d.StateFile == nil || d.StateFile("/h") != SupervisorRenovateStatePath("/h") {
		t.Errorf("renovate state file = %+v", d)
	}
	if _, ok := LookupBuiltinSupervisorPlugin("backups"); ok {
		t.Error("unknown plugin found")
	}
	sup := DefaultSupervisor()
	sup.Alerts.Enabled = true
	alerts, _ := LookupBuiltinSupervisorPlugin("alerts")
	if !alerts.Enabled(sup) || alerts.Active(sup) {
		t.Error("alerts without an enabled source must be enabled but inactive")
	}
	sup.Alerts.Sources = map[string]AlertSource{"s": {Enabled: true}}
	if !alerts.Active(sup) {
		t.Error("alerts with an enabled source must be active")
	}
}

func TestSupervisorBuiltinPluginPerRepoOverridePreservesGlobalFields(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.closeout]\nenabled = true\nmax_fix_rounds = 7\n"+
		"[supervisor.host_hygiene]\ntmp_dir = \"~/scratch\"\nprune_percent = 50\n"+
		"[supervisor.self_release]\nsource_repo = \"~/lotan\"\n")
	writeHomeLayer(t, repo, "[supervisor.closeout]\nmax_rebase_rounds = 5\n"+
		"[supervisor.host_hygiene]\nenabled = true\n[supervisor.vault]\nenabled = true\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	sup := cfg.Supervisor
	if want := (SupervisorCloseout{Enabled: true, MaxRebaseRounds: 5, MaxFixRounds: 7, AutoCloseResearchEpics: true, ReleasePleaseWaitMins: 5}); sup.Closeout != want {
		t.Errorf("closeout = %+v, want %+v", sup.Closeout, want)
	}
	if want := (SupervisorHostHygiene{Enabled: true, TmpDir: "~/scratch", PrunePercent: 50, AlertPercent: 80, MinAgeMinutes: 120}); sup.HostHygiene != want {
		t.Errorf("host_hygiene = %+v, want %+v", sup.HostHygiene, want)
	}
	if sup.SelfRelease.SourceRepo != "~/lotan" || sup.SelfRelease.TagPrefix != "v" || sup.SelfRelease.Enabled {
		t.Errorf("self_release = %+v", sup.SelfRelease)
	}
	if !sup.Vault.Enabled || sup.Vault.RenewIntervalMinutes != 10 {
		t.Errorf("vault = %+v", sup.Vault)
	}
}

func TestSupervisorCustomPluginsMergeByNameAndConfigKey(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.plugins.backups]\nenabled = false\nskill = \"~/skills/backups.md\"\n"+
		"when = \"nightly\"\nconfig = { bucket = \"prod\", region = \"us-east-1\" }\n"+
		"[supervisor.plugins.other]\nskill = \"other.md\"\n")
	writeHomeLayer(t, repo, "[supervisor.plugins.backups]\nenabled = true\nconfig = { bucket = \"staging\" }\n"+
		"[supervisor.plugins.fresh]\nenabled = true\nskill = \"fresh.md\"\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	plugins := cfg.Supervisor.Plugins
	if len(plugins) != 3 {
		t.Fatalf("plugins = %+v", plugins)
	}
	b := plugins["backups"]
	wantConfig := map[string]any{"bucket": "staging", "region": "us-east-1"}
	if !b.Enabled || b.Skill != "~/skills/backups.md" || b.When != "nightly" || !reflect.DeepEqual(b.Config, wantConfig) {
		t.Errorf("backups = %+v", b)
	}
	if o := plugins["other"]; o.Enabled || o.Skill != "other.md" || o.Config == nil || len(o.Config) != 0 {
		t.Errorf("untouched global plugin = %+v", o)
	}
	if f := plugins["fresh"]; !f.Enabled || f.Skill != "fresh.md" || f.Config == nil {
		t.Errorf("per-repo plugin = %+v", f)
	}
}

func TestSupervisorPluginInvalidValuesAreRefusedNamingTheKey(t *testing.T) {
	for _, tc := range []struct{ body, key string }{
		{"[supervisor.closeout]\nmax_rebase_rounds = 0\n", "supervisor.closeout.max_rebase_rounds"},
		{"[supervisor.closeout]\nmax_rebase_rounds = 11\n", "supervisor.closeout.max_rebase_rounds"},
		{"[supervisor.closeout]\nmax_fix_rounds = -1\n", "supervisor.closeout.max_fix_rounds"},
		{"[supervisor.closeout]\nrelease_please_wait_minutes = 31\n", "supervisor.closeout.release_please_wait_minutes"},
		{"[supervisor.deploy]\npersona = \"bad persona\"\n", "supervisor.deploy.persona"},
		{"[supervisor.deploy]\npersona = \"\"\n", "supervisor.deploy.persona"},
		{"[supervisor.self_release]\ntag_prefix = \"bad..tag\"\n", "supervisor.self_release.tag_prefix"},
		{"[supervisor.self_release]\ntag_prefix = \"\"\n", "supervisor.self_release.tag_prefix"},
		{"[supervisor.self_release]\ntag_prefix = \"v v\"\n", "supervisor.self_release.tag_prefix"},
		{"[supervisor.self_release]\nsource_repo = \"~other/lotan\"\n", "supervisor.self_release.source_repo"},
		{"[supervisor.vault]\nrenew_interval_minutes = 0\n", "supervisor.vault.renew_interval_minutes"},
		{"[supervisor.vault]\nrenew_interval_minutes = 1441\n", "supervisor.vault.renew_interval_minutes"},
		{"[supervisor.host_hygiene]\ntmp_dir = \"\"\n", "supervisor.host_hygiene.tmp_dir"},
		{"[supervisor.host_hygiene]\ntmp_dir = \"relative/dir\"\n", "supervisor.host_hygiene.tmp_dir"},
		{"[supervisor.host_hygiene]\ntmp_dir = \"/tmp/a\\u0007b\"\n", "supervisor.host_hygiene.tmp_dir"},
		{"[supervisor.host_hygiene]\nprune_percent = 0\n", "supervisor.host_hygiene.prune_percent"},
		{"[supervisor.host_hygiene]\nalert_percent = 60\n", "supervisor.host_hygiene.alert_percent"},
		{"[supervisor.host_hygiene]\nalert_percent = 100\n", "supervisor.host_hygiene.alert_percent"},
		{"[supervisor.host_hygiene]\nmin_age_minutes = 10081\n", "supervisor.host_hygiene.min_age_minutes"},
		{"[supervisor.vault]\nenabld = true\n", "supervisor.vault.enabld"},
		{"[supervisor.plugins.foo]\nenabled = true\n", "supervisor.plugins.foo.skill"},
		{"[supervisor.plugins.foo]\nenabled = true\nskill = \"foo.txt\"\n", "supervisor.plugins.foo.skill"},
		{"[supervisor.plugins.foo]\nskill = \"~other/foo.md\"\n", "supervisor.plugins.foo.skill"},
		{"[supervisor.plugins.foo]\nskill = \"a\\u0007b.md\"\n", "supervisor.plugins.foo.skill"},
		{"[supervisor.plugins.foo]\nwhen = \"a\\u0007b\"\n", "supervisor.plugins.foo.when"},
		{"[supervisor.plugins.foo]\nnotes = \"" + strings.Repeat("x", 1025) + "\"\n", "supervisor.plugins.foo.notes"},
		{"[supervisor.plugins.foo]\nbogus = 1\n", "supervisor.plugins.foo.bogus"},
		{"[supervisor.plugins.Bad_Name]\nskill = \"x.md\"\n", "Bad_Name"},
		{"[supervisor.plugins.alerts]\nskill = \"x.md\"\n", "supervisor.plugins.alerts"},
		{"[supervisor.plugins.host_hygiene]\nskill = \"x.md\"\n", "supervisor.plugins.host_hygiene"},
		{"[supervisor.plugins.self-release]\nskill = \"x.md\"\n", "supervisor.plugins.self-release"},
		{"[supervisor.plugins.plugins]\nskill = \"x.md\"\n", "supervisor.plugins.plugins"},
		{"[supervisor.plugins.heartbeat]\nskill = \"x.md\"\n", "supervisor.plugins.heartbeat"},
	} {
		_, err := loadLocal(t, tc.body)
		requireRefusalNaming(t, tc.body, err, tc.key)
		if err != nil && strings.Contains(err.Error(), "xxxx") {
			t.Errorf("refusal echoes the value: %v", err)
		}
	}
}

func TestLoadSupervisor(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	got, err := LoadSupervisor(home)
	if err != nil || !reflect.DeepEqual(got, DefaultSupervisor()) {
		t.Fatalf("missing file = %+v, %v", got, err)
	}
	path := writeUserGlobal(t, "[server]\nenabled = false\n")
	if got, err = LoadSupervisor(home); err != nil || !reflect.DeepEqual(got, DefaultSupervisor()) {
		t.Fatalf("no [supervisor] = %+v, %v", got, err)
	}
	writeUserGlobal(t, "[supervisor.vault]\nenabled = true\n[supervisor.alerts.sources.a]\nprovider = \"custom\"\ntransport = \"command\"\ncommand = [\"x\"]\n"+
		"[supervisor.plugins.foo]\nenabled = true\nskill = \"foo.md\"\nconfig = { k = 1 }\n")
	got, err = LoadSupervisor(home)
	if err != nil || !got.Vault.Enabled || got.Plugins["foo"].Config["k"] != int64(1) || len(got.Alerts.Sources) != 1 {
		t.Fatalf("user-global = %+v, %v", got, err)
	}
	for _, tc := range []struct{ body, want string }{
		{"[supervisor.bogus]\nx = 1\n", `unknown key "supervisor.bogus"`},
		{"[supervisor.vault]\nenabld = true\n", `unknown key "supervisor.vault.enabld"`},
		{"[supervisor.plugins.foo]\nbogus = 1\n", `unknown key "supervisor.plugins.foo.bogus"`},
		{"[supervisor.closeout]\nmax_fix_rounds = 99\n", "supervisor.closeout.max_fix_rounds"},
		{"[supervisor.plugins.alerts]\nskill = \"x.md\"\n", "supervisor.plugins.alerts"},
	} {
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadSupervisor(home)
		requireRefusalNaming(t, tc.body, err, path, tc.want)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = LoadSupervisor(home)
	requireRefusalNaming(t, "group-readable", err, path)
}

func TestLoadSupervisorRefusesASymlinkedFile(t *testing.T) {
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	path := writeUserGlobal(t, "[supervisor.vault]\nenabled = true\n")
	target := path + ".real"
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSupervisor(home); err == nil {
		t.Fatal("a symlinked user-global config was accepted")
	}
}

func TestLegacySupervisorLoadersTolerateSiblingPluginTables(t *testing.T) {
	home := writeServerConfig(t, "[supervisor.vault]\nwhatever = 1\n[supervisor.alerts]\nenabled = true\n[supervisor.renovate]\nenabled = true\n")
	if a, err := LoadSupervisorAlerts(home); err != nil || !a.Enabled {
		t.Errorf("LoadSupervisorAlerts = %+v, %v", a, err)
	}
	if r, err := LoadSupervisorRenovate(home); err != nil || !r.Enabled {
		t.Errorf("LoadSupervisorRenovate = %+v, %v", r, err)
	}
}
