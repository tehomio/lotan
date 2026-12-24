package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeServerConfig(t *testing.T, body string) string {
	t.Helper()
	home := privateTempHome(t)
	t.Setenv("HOME", home)
	if body == "" {
		return home
	}
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ServerConfigPath(home), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestLoadServer(t *testing.T) {
	for _, tc := range []struct {
		name, body, want, wantErr string
	}{
		{name: "missing file is the default", want: DefaultServerAddress},
		{name: "other tables are ignored", body: "[other]\nx = 1\n", want: DefaultServerAddress},
		{name: "address honoured", body: "[server]\naddress = \"hub.example:9000\"\n", want: "hub.example:9000"},
		{name: "unknown key refused", body: "[server]\nadress = \"x:1\"\n", wantErr: `unknown key "server.adress"`},
		{name: "bad port refused", body: "[server]\naddress = \"hub.secret:99999\"\n", wantErr: "numeric port"},
		{name: "empty host refused", body: "[server]\naddress = \":7420\"\n", wantErr: "host:port"},
		{name: "control character refused", body: "[server]\naddress = \"hub.secret\\u0007:1\"\n", wantErr: "control characters"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadServer(writeServerConfig(t, tc.body))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Errorf("error echoes the value: %v", err)
				}
				return
			}
			if err != nil || got.Address != tc.want {
				t.Fatalf("LoadServer = %+v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

func TestIsLoopbackAddress(t *testing.T) {
	for addr, want := range map[string]bool{
		"localhost:7420": true, "LocalHost:1": true, "127.0.0.1:7420": true, "[::1]:7420": true,
		"10.0.0.1:7420": false, "example.com:7420": false, "nonsense": false,
	} {
		if got := IsLoopbackAddress(addr); got != want {
			t.Errorf("IsLoopbackAddress(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestLoadServerWorkerKeys(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantErr, wantMode, wantRenew string
		wantTags                                 []string
	}{
		{name: "default mode is standalone", wantMode: ServerModeStandalone},
		{name: "worker mode with tags and renew", body: "[server]\nmode = \"worker\"\nworker_tags = [\"gpu\", \"linux-x86_64.1\"]\nlease_renew_interval = \"30s\"\n",
			wantMode: ServerModeWorker, wantTags: []string{"gpu", "linux-x86_64.1"}, wantRenew: "30s"},
		{name: "unknown mode refused", body: "[server]\nmode = \"leader\"\n", wantErr: "server.mode must be"},
		{name: "uppercase tag refused", body: "[server]\nmode = \"worker\"\nworker_tags = [\"GPU\"]\n", wantErr: "worker_tags"},
		{name: "space in tag refused", body: "[server]\nworker_tags = [\"a b\"]\n", wantErr: "worker_tags"},
		{name: "unparsable renew refused", body: "[server]\nlease_renew_interval = \"soon\"\n", wantErr: "lease_renew_interval"},
		{name: "zero renew refused", body: "[server]\nlease_renew_interval = \"0s\"\n", wantErr: "lease_renew_interval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadServer(writeServerConfig(t, tc.body))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got.Mode != tc.wantMode || got.LeaseRenewInterval != tc.wantRenew ||
				strings.Join(got.WorkerTags, ",") != strings.Join(tc.wantTags, ",") {
				t.Fatalf("LoadServer = %+v, %v; want mode %s tags %v renew %q", got, err, tc.wantMode, tc.wantTags, tc.wantRenew)
			}
		})
	}
}

func TestSupervisorTokenFile(t *testing.T) {
	t.Setenv(SupervisorTokenFileEnv, "")
	for _, tc := range []struct {
		name, body, env, want, wantErr string
	}{
		{name: "unset is empty", want: ""},
		{name: "config key honoured", body: "[server]\nsupervisor_token_file = \"/run/sup.token\"\n", want: "/run/sup.token"},
		{name: "env wins over config", body: "[server]\nsupervisor_token_file = \"/run/sup.token\"\n", env: "/run/env-sup.token", want: "/run/env-sup.token"},
		{name: "env alone", env: "/run/env-sup.token", want: "/run/env-sup.token"},
		{name: "blank config refused", body: "[server]\nsupervisor_token_file = \"  \"\n", wantErr: "server.supervisor_token_file must be"},
		{name: "control character refused", body: "[server]\nsupervisor_token_file = \"/run/a\\u0007b\"\n", wantErr: "server.supervisor_token_file must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(SupervisorTokenFileEnv, tc.env)
			got, err := LoadServer(writeServerConfig(t, tc.body))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadServer: %v", err)
			}
			if resolved := got.ResolvedSupervisorTokenFile(); resolved != tc.want {
				t.Errorf("ResolvedSupervisorTokenFile = %q, want %q", resolved, tc.want)
			}
		})
	}
}
