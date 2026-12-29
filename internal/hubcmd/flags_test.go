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
		string(envDBDriver), string(envDBDSN), string(envLeaseTTL), string(envLeaseAckTimeout), string(envDispatchInterval),
		string(envCloseoutInterval), string(envStrictWorkerAuth), string(envAuthConfig),
		string(envReposConfig), string(envWorkspaceDir),
	} {
		t.Setenv(k, "")
	}
	for _, e := range forgeEnvs {
		t.Setenv(string(e), "")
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

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan-server token` administration subcommands and serve flags
func TestServeFlagsDefaultsAndPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
		want func(ServeConfig) bool
	}{
		{name: "defaults", want: func(c ServeConfig) bool {
			return c.DBDriver == DBDriverSQLite && c.DBDSN == "/home/tester/.lotan/hub.sqlite" &&
				c.LeaseTTL == 5*time.Minute && c.LeaseAckTimeout == 2*time.Minute && c.DispatchInterval == 5*time.Second &&
				c.CloseoutInterval == 30*time.Second && !c.StrictWorkerAuth &&
				c.AuthConfig == "" && c.ReposConfig == "" && c.WorkspaceDir == "/home/tester/.lotan/hub-workspaces"
		}},
		{name: "env beats default", env: map[string]string{
			"LOTAN_SERVER_LEASE_TTL": "2m", "LOTAN_SERVER_CLOSEOUT_INTERVAL": "10s", "LOTAN_SERVER_STRICT_WORKER_AUTH": "true",
			"LOTAN_SERVER_LEASE_ACK_TIMEOUT": "45s",
		},
			want: func(c ServeConfig) bool {
				return c.LeaseTTL == 2*time.Minute && c.CloseoutInterval == 10*time.Second && c.StrictWorkerAuth &&
					c.LeaseAckTimeout == 45*time.Second
			}},
		{name: "flag beats env", env: map[string]string{
			"LOTAN_SERVER_DISPATCH_INTERVAL": "9s", "LOTAN_SERVER_CLOSEOUT_INTERVAL": "9s", "LOTAN_SERVER_LEASE_ACK_TIMEOUT": "9s",
		},
			args: []string{"--dispatch-interval", "1s", "--closeout-interval", "200ms", "--lease-ack-timeout", "3m"},
			want: func(c ServeConfig) bool {
				return c.DispatchInterval == time.Second && c.CloseoutInterval == 200*time.Millisecond &&
					c.LeaseAckTimeout == 3*time.Minute
			}},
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

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Pure-Go GitHub REST client and explicit forge activation in `lotan-server`
func TestServeFlagsBuildTheStandaloneServerForgeFromFlagsAndEnv(t *testing.T) {
	t.Run("none set means no forge", func(t *testing.T) {
		got, err := resolveServe(t, nil)
		if err != nil || got.Forge != nil {
			t.Fatalf("Forge = %v, %v; want none", got.Forge, err)
		}
	})
	t.Run("token file by flags", func(t *testing.T) {
		got, err := resolveServe(t, nil, "--forge-token-file", "~/tok", "--forge-host", "ghe.example.com", "--forge-timeout", "9s")
		if err != nil || got.Forge == nil {
			t.Fatalf("Forge = %v, %v", got.Forge, err)
		}
		if got.Forge.Host() != "ghe.example.com" || got.ForgeConfig.TokenFile != "/home/tester/tok" || got.ForgeConfig.Timeout != 9*time.Second {
			t.Fatalf("ForgeConfig = %+v (host %q)", got.ForgeConfig, got.Forge.Host())
		}
	})
	t.Run("github app by env, allowlist split", func(t *testing.T) {
		got, err := resolveServe(t, map[string]string{
			"LOTAN_SERVER_FORGE_APP_ID": "7", "LOTAN_SERVER_FORGE_INSTALLATION_ID": "99",
			"LOTAN_SERVER_FORGE_PRIVATE_KEY_FILE": "/k.pem", "LOTAN_SERVER_FORGE_REPOSITORIES": " lotan, tehomio/tevel ,",
		})
		if err != nil || got.Forge == nil {
			t.Fatalf("Forge = %v, %v", got.Forge, err)
		}
		if c := got.ForgeConfig; c.AppID != 7 || c.InstallationID != 99 || len(c.Repositories) != 2 {
			t.Fatalf("ForgeConfig = %+v", c)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Pure-Go GitHub REST client and explicit forge activation in `lotan-server`
func TestServeFlagsRefuseAnInvalidServerForge(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		args []string
	}{
		"timeout without a credential mode": {args: []string{"--forge-timeout", "5s"}},
		"host without a credential mode":    {env: map[string]string{"LOTAN_SERVER_FORGE_HOST": "ghe.example.com"}},
		"token file and env":                {args: []string{"--forge-token-file", "/t", "--forge-token-env", "X"}},
		"zero timeout":                      {args: []string{"--forge-token-env", "X", "--forge-timeout", "0s"}},
		"unparsable env app id":             {env: map[string]string{"LOTAN_SERVER_FORGE_APP_ID": "x"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := resolveServe(t, tc.env, tc.args...); err == nil {
				t.Fatalf("Resolve accepted %+v", got)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#`lotan-server token` administration subcommands and serve flags
func TestServeFlagsRefusesInvalidValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
	}{
		{name: "zero lease ttl", args: []string{"--lease-ttl", "0s"}},
		{name: "negative dispatch interval", args: []string{"--dispatch-interval=-1s"}},
		{name: "zero closeout interval", args: []string{"--closeout-interval", "0s"}},
		{name: "zero lease ack timeout", args: []string{"--lease-ack-timeout", "0s"}},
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
