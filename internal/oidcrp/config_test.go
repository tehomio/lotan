package oidcrp_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/oidcrp"
)

// writeSecret writes a client secret file and returns its path.
func writeSecret(t *testing.T, secret string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "client-secret")
	if err := os.WriteFile(p, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// baseDoc is a valid configuration for issuer with the given secret file.
func baseDoc(issuer, secretFile string) string {
	return `issuer = "` + issuer + `"
client_id = "hub"
client_secret_file = "` + secretFile + `"
public_urls = ["https://hub.example.test", "http://127.0.0.1:7420"]

[roles]
viewer = ["readers"]
operator = ["ops"]
admin = ["admins"]
`
}

func TestParseConfigAppliesDefaults(t *testing.T) {
	cfg, err := oidcrp.ParseConfig(baseDoc("https://idp.example.test", writeSecret(t, "s3cret")))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IdleTimeout != 8*time.Hour || cfg.AbsoluteTimeout != 24*time.Hour || cfg.ReauthWindow != 15*time.Minute {
		t.Fatalf("session lifetimes = %v/%v/%v, want 8h/24h/15m", cfg.IdleTimeout, cfg.AbsoluteTimeout, cfg.ReauthWindow)
	}
	if strings.Join(cfg.Scopes, " ") != "openid profile email" || cfg.GroupsClaim != "groups" || cfg.UsernameClaim != "preferred_username" {
		t.Fatalf("defaults = %v %q %q", cfg.Scopes, cfg.GroupsClaim, cfg.UsernameClaim)
	}
}

func TestParseConfigRefusesInvalidDocumentsNamingTheKey(t *testing.T) {
	secret := writeSecret(t, "s3cret")
	base := baseDoc("https://idp.example.test", secret)
	for name, c := range map[string]struct {
		doc     string
		wantKey string
	}{
		"unknown top-level key holding a secret": {doc: `client_secret = "inline-value-0xC0FFEE"` + "\n" + base, wantKey: "client_secret"},
		"unknown nested key":                     {doc: base + "superuser = [\"root\"]\n", wantKey: "roles.superuser"},
		"invalid duration":                       {doc: base + "[session]\nidle_timeout = \"soon\"\n", wantKey: "session.idle_timeout"},
		"non-positive duration":                  {doc: base + "[session]\nidle_timeout = \"-1h\"\n", wantKey: "session.idle_timeout"},
		"idle longer than absolute":              {doc: base + "[session]\nidle_timeout = \"25h\"\n", wantKey: "session.idle_timeout"},
		"plain-http remote issuer":               {doc: strings.Replace(base, "https://idp", "http://idp", 1), wantKey: "issuer"},
		"missing secret file":                    {doc: strings.Replace(base, secret, secret+".missing", 1), wantKey: "client_secret_file"},
		"scopes without openid":                  {doc: `scopes = ["profile"]` + "\n" + base, wantKey: "scopes"},
		"public URL with a path":                 {doc: strings.Replace(base, "https://hub.example.test", "https://hub.example.test/x", 1), wantKey: "public_urls"},
		"unknown second-factor role":             {doc: base + "[second_factor]\nroles = [\"root\"]\namr = [\"mfa\"]\n", wantKey: "second_factor.roles"},
		"second factor without a definition":     {doc: base + "[second_factor]\nroles = [\"admin\"]\n", wantKey: "second_factor"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := oidcrp.ParseConfig(c.doc)
			if err == nil {
				t.Fatal("ParseConfig accepted the document")
			}
			if !strings.Contains(err.Error(), c.wantKey) {
				t.Fatalf("error %q does not name %q", err, c.wantKey)
			}
			if strings.Contains(err.Error(), "0xC0FFEE") {
				t.Fatalf("error %q repeats a secret value", err)
			}
		})
	}
}

func TestRoleForPicksTheHighestRoleAndHonoursAdminSubjects(t *testing.T) {
	cfg, err := oidcrp.ParseConfig(baseDoc("https://idp.example.test", writeSecret(t, "s")))
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := cfg.RoleFor("u1", []string{"readers", "admins", "ops"}); !ok || r != oidcrp.RoleAdmin {
		t.Fatalf("RoleFor = %q %v, want admin", r, ok)
	}
	if _, ok := cfg.RoleFor("u1", []string{"strangers"}); ok {
		t.Fatal("an unmapped user got a role")
	}
	restricted, err := oidcrp.ParseConfig(`admin_subjects = ["root-subject"]` + "\n" + baseDoc("https://idp.example.test", writeSecret(t, "s")))
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := restricted.RoleFor("u1", []string{"admins", "ops"}); r != oidcrp.RoleOperator {
		t.Fatalf("admin group without an admin subject = %q, want operator", r)
	}
	if r, _ := restricted.RoleFor("root-subject", []string{"admins"}); r != oidcrp.RoleAdmin {
		t.Fatalf("listed admin subject = %q, want admin", r)
	}
}
