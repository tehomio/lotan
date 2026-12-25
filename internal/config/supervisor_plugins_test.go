package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Unified local-only built-in supervisor plugin tables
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
	if len(builtins) != 10 {
		t.Fatalf("built-ins = %d, want 10", len(builtins))
	}
	for _, d := range builtins {
		if d.Enabled(sup) || d.Active(sup) {
			t.Errorf("%s is enabled or active by default", d.Name)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Unified local-only built-in supervisor plugin tables
func TestBuiltinSupervisorPluginRegistry(t *testing.T) {
	var names []string
	for _, d := range BuiltinSupervisorPlugins() {
		names = append(names, d.Name)
	}
	want := []string{"alerts", "closeout", "defects", "deploy", "devops", "host_hygiene", "renovate", "self_release", "unblock", "vault"}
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

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Unified local-only built-in supervisor plugin tables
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

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Local-only custom supervisor plugins (`[supervisor.plugins.<name>]`)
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

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Local-only custom supervisor plugins (`[supervisor.plugins.<name>]`)
// @spec-ref: openspec/specs/lotan/configuration/spec.md#Local-only optional deterministic `command` check hook on `[supervisor.plugins.<name>]`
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
		{"[supervisor.vault]\naddress = \"http://vault.internal.example:8200\"\n", "supervisor.vault.address"},
		{"[supervisor.vault]\naddress = \"https://user:secret@vault.example\"\n", "supervisor.vault.address"},
		{"[supervisor.vault]\naddress = \"vault.example:8200\"\n", "supervisor.vault.address"},
		{"[supervisor.vault]\ntoken_file = \"~other/.vault-token\"\n", "supervisor.vault.token_file"},
		{"[supervisor.vault]\ntoken_file = \"/run/a\\u0007b\"\n", "supervisor.vault.token_file"},
		{"[supervisor.plugins.foo]\ncommand = [\"ok\", \"\"]\n", "supervisor.plugins.foo.command"},
		{"[supervisor.plugins.foo]\ncommand = [\"ok\\u0007\"]\n", "supervisor.plugins.foo.command"},
		{"[supervisor.plugins.foo]\ninterval_seconds = 59\n", "supervisor.plugins.foo.interval_seconds"},
		{"[supervisor.plugins.foo]\ninterval_seconds = 86401\n", "supervisor.plugins.foo.interval_seconds"},
		{"[supervisor.plugins.foo]\ninterval_seconds = -5\n", "supervisor.plugins.foo.interval_seconds"},
		{"[supervisor.host_hygiene]\ntmp_dir = \"\"\n", "supervisor.host_hygiene.tmp_dir"},
		{"[supervisor.host_hygiene]\ntmp_dir = \"relative/dir\"\n", "supervisor.host_hygiene.tmp_dir"},
		{"[supervisor.host_hygiene]\ntmp_dir = \"/tmp/a\\u0007b\"\n", "supervisor.host_hygiene.tmp_dir"},
		{"[supervisor.host_hygiene]\nprune_percent = 0\n", "supervisor.host_hygiene.prune_percent"},
		{"[supervisor.host_hygiene]\nalert_percent = 60\n", "supervisor.host_hygiene.alert_percent"},
		{"[supervisor.host_hygiene]\nalert_percent = 100\n", "supervisor.host_hygiene.alert_percent"},
		{"[supervisor.host_hygiene]\nmin_age_minutes = 10081\n", "supervisor.host_hygiene.min_age_minutes"},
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
		if err != nil && (strings.Contains(err.Error(), "xxxx") || strings.Contains(err.Error(), "secret") ||
			strings.Contains(err.Error(), "vault.internal.example") || strings.Contains(err.Error(), ".vault-token")) {
			t.Errorf("refusal echoes the value: %v", err)
		}
	}
}

// @spec-drift-reviewed: lotan-7xqnj
// @spec-ref: openspec/specs/lotan/configuration/spec.md#Unified standalone user-global supervisor loader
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

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Unified standalone user-global supervisor loader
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

func TestLoadSupervisorAlertsToleratesSiblingPluginTables(t *testing.T) {
	home := writeServerConfig(t, "[supervisor.vault]\nwhatever = 1\n[supervisor.alerts]\nenabled = true\n")
	if a, err := LoadSupervisorAlerts(home); err != nil || !a.Enabled {
		t.Errorf("LoadSupervisorAlerts = %+v, %v", a, err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Local-only optional deterministic `command` check hook on `[supervisor.plugins.<name>]`
func TestSupervisorVaultAndCustomPluginNewKeysLoadAndMerge(t *testing.T) {
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.vault]\naddress = \"https://vault.example:8200\"\ntoken_file = \"~/.vault-token-ops\"\n"+
		"[supervisor.plugins.hook]\nenabled = true\nskill = \"hook.md\"\ncommand = [\"/usr/bin/check\", \"--fast\"]\ninterval_seconds = 120\n")
	writeHomeLayer(t, repo, "[supervisor.plugins.hook]\ninterval_seconds = 3600\n")
	sup := mustLoadFrom(t, repo).Supervisor
	if sup.Vault.Address != "https://vault.example:8200" || sup.Vault.TokenFile != "~/.vault-token-ops" {
		t.Errorf("vault = %+v", sup.Vault)
	}
	hook := sup.Plugins["hook"]
	if !reflect.DeepEqual([]string(hook.Command), []string{"/usr/bin/check", "--fast"}) || hook.IntervalSeconds != 3600 {
		t.Errorf("hook = %+v, want the lower layer's command with the per-repo interval", hook)
	}
}

func mustLoadFrom(t *testing.T, repo string) Config {
	t.Helper()
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func deprecationLines(buf string) []string {
	var out []string
	for _, l := range nonEmptyLines(buf) {
		if strings.Contains(l, "is deprecated") {
			out = append(out, l)
		}
	}
	return out
}

func TestSupervisorDeprecatedRuntimeKeysWarnAndFallBack(t *testing.T) {
	const body = "[supervisor.runtime]\nvault_renew_enabled = true\nvault_address = \"https://vault.example:8200\"\ntmp_cleanup_enabled = true\n"
	t.Run("Load", func(t *testing.T) {
		buf := captureRetiredKeyWarnings(t)
		repo := newRepo(t)
		path := writeUserGlobal(t, body)
		sup := mustLoadFrom(t, repo).Supervisor
		if !sup.Vault.Enabled || sup.Vault.Address != "https://vault.example:8200" || !sup.HostHygiene.Enabled {
			t.Errorf("deprecated keys did not fall back: vault=%+v hygiene=%+v", sup.Vault, sup.HostHygiene)
		}
		lines := deprecationLines(buf.String())
		if len(lines) != 3 {
			t.Fatalf("deprecation lines = %q, want one per deprecated key", lines)
		}
		for i, want := range []string{"[supervisor.vault] enabled", "[supervisor.vault] address", "[supervisor.host_hygiene] enabled"} {
			if !strings.Contains(lines[i], path) || !strings.Contains(lines[i], want) {
				t.Errorf("line %d = %q, want file %s and replacement %s", i, lines[i], path, want)
			}
		}
		if strings.Contains(buf.String(), "vault.example") {
			t.Errorf("warning echoes a value: %s", buf)
		}
	})
	t.Run("LoadSupervisor", func(t *testing.T) {
		buf := captureRetiredKeyWarnings(t)
		home := privateTempHome(t)
		t.Setenv("HOME", home)
		writeUserGlobal(t, body)
		sup, err := LoadSupervisor(home)
		if err != nil || !sup.Vault.Enabled || sup.Vault.Address != "https://vault.example:8200" || !sup.HostHygiene.Enabled {
			t.Fatalf("LoadSupervisor = vault %+v hygiene %+v, %v", sup.Vault, sup.HostHygiene, err)
		}
		if n := len(deprecationLines(buf.String())); n != 3 {
			t.Errorf("deprecation lines = %d, want 3: %s", n, buf)
		}
	})
	t.Run("LoadSupervisorRuntime", func(t *testing.T) {
		buf := captureRetiredKeyWarnings(t)
		home := privateTempHome(t)
		t.Setenv("HOME", home)
		writeUserGlobal(t, body)
		rt, err := LoadSupervisorRuntime(home)
		if err != nil || !rt.VaultRenewEnabled || !rt.TmpCleanupEnabled {
			t.Fatalf("LoadSupervisorRuntime = %+v, %v", rt, err)
		}
		if n := len(deprecationLines(buf.String())); n != 3 {
			t.Errorf("deprecation lines = %d, want 3: %s", n, buf)
		}
	})
}

func TestSupervisorAuthoritativePluginKeysWinOverDeprecatedRuntimeKeys(t *testing.T) {
	captureRetiredKeyWarnings(t)
	repo := newRepo(t)
	// The deprecated keys are in the user-global layer; the authoritative ones in a
	// different (higher) layer, and one in a lower layer than the deprecated key.
	writeUserGlobal(t, "[supervisor.host_hygiene]\nenabled = false\n"+
		"[supervisor.runtime]\nvault_renew_enabled = true\nvault_address = \"https://old.example\"\ntmp_cleanup_enabled = true\n")
	writeHomeLayer(t, repo, "[supervisor.vault]\nenabled = false\naddress = \"https://new.example\"\n")
	sup := mustLoadFrom(t, repo).Supervisor
	if sup.Vault.Enabled || sup.Vault.Address != "https://new.example" || sup.HostHygiene.Enabled {
		t.Errorf("deprecated keys overrode authoritative: vault=%+v hygiene=%+v", sup.Vault, sup.HostHygiene)
	}
	// An explicit authoritative false beats a deprecated true, in LoadSupervisor too.
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	writeUserGlobal(t, "[supervisor.vault]\nenabled = false\n[supervisor.runtime]\nvault_renew_enabled = true\n")
	got, err := LoadSupervisor(home)
	if err != nil || got.Vault.Enabled {
		t.Errorf("LoadSupervisor vault = %+v, %v; the authoritative false must win", got.Vault, err)
	}
}

func TestSupervisorDeprecatedRuntimeAddressIsValidatedAsVaultAddress(t *testing.T) {
	captureRetiredKeyWarnings(t)
	_, err := loadLocal(t, "[supervisor.runtime]\nvault_address = \"http://vault.internal.example\"\n")
	requireRefusalNaming(t, "deprecated address", err, "supervisor.vault.address")
	if err != nil && strings.Contains(err.Error(), "vault.internal.example") {
		t.Errorf("refusal echoes the address: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#`[supervisor.runtime]` is strictly local-only configuration
func TestSupervisorCommittedLayerStillRefusesDeprecatedRuntimeKeys(t *testing.T) {
	mustRefuse(t, "[supervisor.runtime]\nvault_renew_enabled = true\n", "supervisor")
}

// @spec-ref: openspec/specs/lotan/configuration/spec.md#Local-only custom supervisor plugins (`[supervisor.plugins.<name>]`)
func TestValidateCustomPluginSkills(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	ok := filepath.Join(repo, "skills", "ok.md")
	if err := os.WriteFile(ok, []byte("# skill\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(repo, "skills", "locked.md")
	if err := os.WriteFile(unreadable, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	dirSkill := filepath.Join(repo, "skills", "dir.md")
	if err := os.Mkdir(dirSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	sup := func(name, skill string, enabled bool) Supervisor {
		return Supervisor{Plugins: map[string]SupervisorCustomPlugin{name: {Enabled: enabled, Skill: skill}}}
	}
	for _, tc := range []struct {
		name     string
		sup      Supervisor
		repoRoot string
		wantErr  string // "" = accepted
	}{
		{"absolute readable file", sup("p", ok, true), "", ""},
		{"repo-relative readable file", sup("p", "skills/ok.md", true), repo, ""},
		{"disabled plugins are not checked", sup("p", "skills/missing.md", false), repo, ""},
		{"missing", sup("p", "skills/missing.md", true), repo, "supervisor.plugins.p.skill"},
		{"directory", sup("p", dirSkill, true), repo, "supervisor.plugins.p.skill"},
		{"relative path without a repo root", sup("p", "skills/ok.md", true), "", "supervisor.plugins.p.skill"},
		{"~user form", sup("p", "~other/x.md", true), repo, "supervisor.plugins.p.skill"},
	} {
		err := ValidateCustomPluginSkills(tc.sup, tc.repoRoot)
		if tc.wantErr == "" {
			if err != nil {
				t.Errorf("%s: %v", tc.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
			t.Errorf("%s: err = %v, want it naming %s", tc.name, err, tc.wantErr)
		} else if strings.Contains(err.Error(), repo) {
			t.Errorf("%s: refusal echoes the path: %v", tc.name, err)
		}
	}
	if os.Geteuid() != 0 {
		err := ValidateCustomPluginSkills(sup("p", unreadable, true), "")
		if err == nil || !strings.Contains(err.Error(), "supervisor.plugins.p.skill") {
			t.Errorf("unreadable: err = %v", err)
		}
	}
}

func TestSupervisorVaultLocalRenewInHubModeDefaultAndOptIn(t *testing.T) {
	if def := DefaultSupervisorVault(); def.LocalRenewInHubMode {
		t.Fatalf("DefaultSupervisorVault().LocalRenewInHubMode = true, want false")
	}
	repo := newRepo(t)
	writeUserGlobal(t, "[supervisor.vault]\nenabled = true\nlocal_renew_in_hub_mode = true\n")
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load = %v", err)
	}
	if !cfg.Supervisor.Vault.Enabled || !cfg.Supervisor.Vault.LocalRenewInHubMode {
		t.Fatalf("vault = %+v, want Enabled=true LocalRenewInHubMode=true", cfg.Supervisor.Vault)
	}
}

func TestSupervisorRuntimeMCPHealthIntervalValidation(t *testing.T) {
	if def := DefaultSupervisorRuntime(); def.MCPHealthIntervalSeconds != 300 {
		t.Fatalf("DefaultSupervisorRuntime().MCPHealthIntervalSeconds = %d, want 300", def.MCPHealthIntervalSeconds)
	}
	for _, valid := range []int{0, 30, 300, 3600} {
		r := DefaultSupervisorRuntime()
		r.MCPHealthIntervalSeconds = valid
		if err := validateSupervisorRuntime(r); err != nil {
			t.Errorf("mcp_health_interval_seconds=%d: unexpected error %v", valid, err)
		}
	}
	for _, invalid := range []int{-1, 1, 29, 3601} {
		r := DefaultSupervisorRuntime()
		r.MCPHealthIntervalSeconds = invalid
		err := validateSupervisorRuntime(r)
		if err == nil || !strings.Contains(err.Error(), "supervisor.runtime.mcp_health_interval_seconds") {
			t.Errorf("mcp_health_interval_seconds=%d: err = %v, want refusal naming key", invalid, err)
		}
	}
}
