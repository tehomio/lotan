package hubcmd

import (
	"testing"
	"time"

	"github.com/spf13/pflag"
)

// resolveServe binds the serve flags with the given environment and parses
// args, returning the resolved config.
func resolveServe(t *testing.T, env map[string]string, args ...string) (ServeConfig, error) {
	t.Helper()
	t.Setenv("HOME", "/home/tester")
	for _, k := range []string{
		string(envDBDriver), string(envDBDSN), string(envLeaseTTL), string(envDispatchInterval),
		string(envStrictWorkerAuth), string(envAuthConfig), string(envReposConfig), string(envWorkspaceDir),
	} {
		t.Setenv(k, "")
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	fs := pflag.NewFlagSet("serve", pflag.ContinueOnError)
	f := BindServeFlags(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	return f.Resolve()
}

func TestServeFlagsDefaultsAndPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
		want func(ServeConfig) bool
	}{
		{name: "defaults", want: func(c ServeConfig) bool {
			return c.DBDriver == DBDriverSQLite && c.DBDSN == "/home/tester/.lotan/hub.sqlite" &&
				c.LeaseTTL == 5*time.Minute && c.DispatchInterval == 5*time.Second && !c.StrictWorkerAuth &&
				c.AuthConfig == "" && c.ReposConfig == "" && c.WorkspaceDir == "/home/tester/.lotan/hub-workspaces"
		}},
		{name: "env beats default", env: map[string]string{"LOTAN_SERVER_LEASE_TTL": "2m", "LOTAN_SERVER_STRICT_WORKER_AUTH": "true"},
			want: func(c ServeConfig) bool { return c.LeaseTTL == 2*time.Minute && c.StrictWorkerAuth }},
		{name: "flag beats env", env: map[string]string{"LOTAN_SERVER_DISPATCH_INTERVAL": "9s"},
			args: []string{"--dispatch-interval", "1s"}, want: func(c ServeConfig) bool { return c.DispatchInterval == time.Second }},
		{name: "flag beats env for workspace", env: map[string]string{"LOTAN_SERVER_WORKSPACE_DIR": "/srv/a"},
			args: []string{"--workspace-dir=/srv/b"}, want: func(c ServeConfig) bool { return c.WorkspaceDir == "/srv/b" }},
		{name: "postgres dsn implies postgres", args: []string{"--db-dsn", "postgres://u@h/db"},
			want: func(c ServeConfig) bool { return c.DBDriver == DBDriverPostgres && c.DBDSN == "postgres://u@h/db" }},
		{name: "postgresql env dsn implies postgres", env: map[string]string{"LOTAN_SERVER_DB_DSN": "postgresql://h/db"},
			want: func(c ServeConfig) bool { return c.DBDriver == DBDriverPostgres }},
		{name: "env driver postgres", env: map[string]string{"LOTAN_SERVER_DB_DRIVER": "postgres"},
			args: []string{"--db-dsn", "host=h dbname=x"}, want: func(c ServeConfig) bool { return c.DBDriver == DBDriverPostgres }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveServe(t, tc.env, tc.args...)
			if err != nil || !tc.want(got) {
				t.Fatalf("Resolve = %+v, %v", got, err)
			}
		})
	}
}

func TestServeFlagsRefusesInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
	}{
		{name: "zero lease ttl", args: []string{"--lease-ttl", "0s"}},
		{name: "negative dispatch interval", args: []string{"--dispatch-interval=-1s"}},
		{name: "unparsable lease ttl", args: []string{"--lease-ttl", "soon"}},
		{name: "unknown driver", args: []string{"--db-driver", "mysql"}},
		{name: "explicit sqlite with postgres dsn", args: []string{"--db-driver", "sqlite", "--db-dsn", "postgres://h/db"}},
		{name: "env zero dispatch interval", env: map[string]string{"LOTAN_SERVER_DISPATCH_INTERVAL": "0"}},
		{name: "env bad bool", env: map[string]string{"LOTAN_SERVER_STRICT_WORKER_AUTH": "maybe"}},
		{name: "env bad lease ttl", env: map[string]string{"LOTAN_SERVER_LEASE_TTL": "x"}},
		{name: "empty dsn", args: []string{"--db-dsn="}},
		{name: "tilde user form refused", args: []string{"--workspace-dir", "~bob/ws"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := resolveServe(t, tc.env, tc.args...); err == nil {
				t.Fatalf("Resolve accepted %+v", got)
			}
		})
	}
}
