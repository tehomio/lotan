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
	if err := os.MkdirAll(filepath.Join(home, ".shachar"), 0o700); err != nil {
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
