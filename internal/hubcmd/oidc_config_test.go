package hubcmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const oidcTestSecret = "oidc-client-secret-51d2"

// writeOIDCConfig writes a client secret and an --oidc-config document
// (plus extra TOML appended) and returns the config path.
func writeOIDCConfig(t *testing.T, extra string) string {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(dir, "client-secret")
	if err := os.WriteFile(secret, []byte(oidcTestSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	// The issuer is unreachable on purpose: startup must not contact it.
	doc := `issuer = "https://127.0.0.1:1/realm"
client_id = "hub"
client_secret_file = "` + secret + `"
public_urls = ["http://127.0.0.1:7420"]

[roles]
operator = ["ops"]
` + extra
	p := filepath.Join(dir, "oidc.toml")
	if err := os.WriteFile(p, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestServeRefusesAnInvalidOrUnauthenticatedOIDCConfigBeforeOpeningTheStore(t *testing.T) {
	for name, c := range map[string]struct {
		args      func(t *testing.T) []string
		wantInErr string
	}{
		"with --insecure-no-auth": {
			args: func(t *testing.T) []string {
				return []string{"--insecure-no-auth", "--oidc-config", writeOIDCConfig(t, "")}
			},
			wantInErr: "--insecure-no-auth",
		},
		"an unknown key": {
			args: func(t *testing.T) []string {
				return []string{"--oidc-config", writeOIDCConfig(t, "superuser = [\"root\"]\n")}
			},
			wantInErr: "unknown key roles.superuser",
		},
		"an invalid value": {
			args: func(t *testing.T) []string {
				return []string{"--oidc-config", writeOIDCConfig(t, "[session]\nidle_timeout = \"-1h\"\n")}
			},
			wantInErr: "session.idle_timeout",
		},
	} {
		t.Run(name, func(t *testing.T) {
			privateHome(t)
			setServerEnv(t, envOIDCConfig, "")
			dsn := filepath.Join(t.TempDir(), "hub.sqlite")
			code, stderr := runServe(t, append([]string{"--db-dsn", dsn}, c.args(t)...)...)
			if code != 2 || !strings.Contains(stderr, c.wantInErr) {
				t.Fatalf("serve = %d (stderr %q), want 2 naming %q", code, stderr, c.wantInErr)
			}
			if strings.Contains(stderr, oidcTestSecret) {
				t.Fatalf("stderr leaks the client secret: %q", stderr)
			}
			if _, err := os.Stat(dsn); !os.IsNotExist(err) {
				t.Fatalf("serve opened the hub store before refusing: %v", err)
			}
		})
	}
}

func TestServeStartsWithAnOIDCConfigWhileTheProviderIsUnreachable(t *testing.T) {
	var stderr bytes.Buffer
	setServerEnv(t, envOIDCConfig, "")
	startServe(t, &stderr, "--db-dsn", filepath.Join(t.TempDir(), "hub.sqlite"), "--oidc-config", writeOIDCConfig(t, ""))
	t.Cleanup(func() {
		if strings.Contains(stderr.String(), oidcTestSecret) {
			t.Errorf("serve logged the client secret: %q", stderr.String())
		}
	})
}
