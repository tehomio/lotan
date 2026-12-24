package security

import (
	"errors"
	"testing"
)

func TestNormalizeSecretType(t *testing.T) {
	for in, want := range map[string]string{
		"github_personal_access_token": "github-pat",
		"GitHub-PAT":                   "github-pat",
		"vault_token":                  "vault-token",
		"":                             "",
		zeRAWT:                         "generic",
		"slack_incoming_webhook_url_x": "generic",
	} {
		if got := NormalizeSecretType(in); got != want {
			t.Errorf("NormalizeSecretType(%q) = %q, want %q", in, got, want)
		}
	}
	for name := range secretTypes {
		if got := NormalizeSecretType(name); got != name || !IsSecretTypeVocabulary(got) {
			t.Errorf("canonical %q normalises to %q", name, got)
		}
	}
	for alias, name := range secretTypeAliases {
		if !IsSecretTypeVocabulary(name) || NormalizeSecretType(alias) != name {
			t.Errorf("alias %q maps outside the vocabulary: %q", alias, name)
		}
	}
}

func TestAssertFindingCleanRefusesSecretTypeOutsideVocabulary(t *testing.T) {
	f := Finding{Kind: KindSecretLeak, Severity: SeverityCritical, Title: "Secret detected", SecretType: "slack_incoming_webhook_url_x"}
	if err := AssertFindingClean(f); !errors.Is(err, ErrRawSecret) || err.Error() != ErrRawSecret.Error()+" in secret_type" {
		t.Fatalf("AssertFindingClean = %v", err)
	}
	f.SecretType = "slack-webhook-url"
	if err := AssertFindingClean(f); err != nil {
		t.Fatalf("canonical secret type refused: %v", err)
	}
}
