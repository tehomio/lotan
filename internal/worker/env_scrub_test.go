package worker

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

var ambientSample = []string{
	"PATH=/usr/bin", "HOME=/home/u", "LC_ALL=C", "XDG_CONFIG_HOME=/x", "MISE_SHELL=bash",
	"HTTPS_PROXY=http://proxy:3128", "SSL_CERT_FILE=/ca.pem", "GIT_AUTHOR_NAME=A",
	"AWS_ACCESS_KEY_ID=AKIA", "AWS_SECRET_ACCESS_KEY=s", "VAULT_TOKEN=t",
	"SSH_AUTH_SOCK=/sock", "KUBECONFIG=/kube", "MY_API_SECRET=shh", "TRACEPARENT=00-x",
	"LOTAN_CA_BUNDLE=/lotan-ca.pem",
}

func TestEnvScrubDefaultKeepsOnlyTheSafeBaseline(t *testing.T) {
	got := ScrubEnv(ambientSample, config.DefaultEnvPolicy())
	for _, keep := range []string{"PATH", "HOME", "LC_ALL", "XDG_CONFIG_HOME", "MISE_SHELL", "HTTPS_PROXY", "SSL_CERT_FILE", "GIT_AUTHOR_NAME", "LOTAN_CA_BUNDLE"} {
		if _, ok := got[keep]; !ok {
			t.Errorf("baseline variable %s was scrubbed", keep)
		}
	}
	for _, drop := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "VAULT_TOKEN", "SSH_AUTH_SOCK", "KUBECONFIG", "MY_API_SECRET", "TRACEPARENT"} {
		if _, ok := got[drop]; ok {
			t.Errorf("%s survived the scrub", drop)
		}
	}
}

func TestEnvScrubAllowAddsAndDenyAlwaysWins(t *testing.T) {
	got := ScrubEnv(ambientSample, config.EnvPolicy{
		Mode:  config.EnvPolicyScrub,
		Allow: []string{"AWS_*", "SSH_AUTH_SOCK", "VAULT_TOKEN"},
		Deny:  []string{"AWS_SECRET_*", "HOME", "VAULT_TOKEN"},
	})
	if got["AWS_ACCESS_KEY_ID"] != "AKIA" || got["SSH_AUTH_SOCK"] != "/sock" {
		t.Errorf("allowed variables missing: %v", got)
	}
	for _, name := range []string{"AWS_SECRET_ACCESS_KEY", "HOME", "VAULT_TOKEN", "KUBECONFIG"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s present, want denied or never allowed", name)
		}
	}
}

func TestEnvScrubInheritKeepsEverythingButDeny(t *testing.T) {
	got := ScrubEnv(ambientSample, config.EnvPolicy{Mode: config.EnvPolicyInherit, Deny: []string{"AWS_*", "VAULT_TOKEN"}})
	for _, keep := range []string{"PATH", "SSH_AUTH_SOCK", "KUBECONFIG", "MY_API_SECRET", "TRACEPARENT"} {
		if _, ok := got[keep]; !ok {
			t.Errorf("inherit mode dropped %s", keep)
		}
	}
	for _, drop := range []string{"AWS_ACCESS_KEY_ID", "VAULT_TOKEN"} {
		if _, ok := got[drop]; ok {
			t.Errorf("inherit mode kept denied %s", drop)
		}
	}
}

func TestEnvScrubCargoTargetDirBaselineAndDenyPrecedence(t *testing.T) {
	// Unset: never injected.
	if got := ScrubEnv(ambientSample, config.DefaultEnvPolicy()); got["CARGO_TARGET_DIR"] != "" {
		t.Errorf("unset CARGO_TARGET_DIR injected as %q", got["CARGO_TARGET_DIR"])
	}
	withCargo := append(append([]string{}, ambientSample...), "CARGO_TARGET_DIR=/var/tmp/cargo-shared")
	// Set: kept by default scrub baseline.
	if got := ScrubEnv(withCargo, config.DefaultEnvPolicy()); got["CARGO_TARGET_DIR"] != "/var/tmp/cargo-shared" {
		t.Errorf("default scrub CARGO_TARGET_DIR = %q, want /var/tmp/cargo-shared", got["CARGO_TARGET_DIR"])
	}
	// Explicit deny wins over baseline.
	if got := ScrubEnv(withCargo, config.EnvPolicy{Mode: config.EnvPolicyScrub, Deny: []string{"CARGO_TARGET_DIR"}}); got["CARGO_TARGET_DIR"] != "" {
		t.Errorf("denied CARGO_TARGET_DIR survived scrub as %q", got["CARGO_TARGET_DIR"])
	}
}
