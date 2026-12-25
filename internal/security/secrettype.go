package security

import (
	"strings"
	"unicode"
)

// SecretTypeGeneric is the secret type of a leak whose producer named a type
// outside the vocabulary.
const SecretTypeGeneric = "generic"

// secretTypes is the closed secret_type vocabulary: lower-kebab canonical
// names. It covers the rule ids gitleaks and trivy emit for their default
// rules, trivy's secret categories, the detector names secret scanners report
// through SARIF or the generic batch, and GitHub secret-scanning types.
var secretTypes = map[string]bool{
	SecretTypeGeneric: true,
	// Generic shapes.
	"generic-api-key": true, "private-key": true, "password": true, "jwt": true,
	"basic-auth": true, "bearer-token": true, "connection-string": true,
	// Providers (trivy categories, trufflehog detectors).
	"aws": true, "azure": true, "gcp": true, "github": true, "gitlab": true,
	"slack": true, "stripe": true, "twilio": true, "sendgrid": true,
	"mailgun": true, "mailchimp": true, "heroku": true, "digitalocean": true,
	"shopify": true, "npm": true, "pypi": true, "docker": true, "openai": true,
	"anthropic": true, "hashicorp": true, "atlassian": true, "okta": true,
	"datadog": true, "new-relic": true, "dropbox": true, "facebook": true,
	"twitter": true, "linear": true, "discord": true, "telegram": true,
	"square": true, "paypal": true, "pulumi": true, "doppler": true,
	"alibaba": true, "huggingface": true, "databricks": true, "grafana": true,
	"sentry": true, "postman": true, "rubygems": true, "nuget": true,
	"hubspot": true, "asana": true, "jfrog": true, "snyk": true,
	// AWS.
	"aws-access-key-id": true, "aws-secret-access-key": true,
	"aws-session-token": true, "aws-access-token": true, "aws-account-id": true,
	// GitHub.
	"github-pat": true, "github-fine-grained-pat": true, "github-oauth": true,
	"github-app-token": true, "github-refresh-token": true,
	"github-ssh-private-key": true,
	// GitLab.
	"gitlab-pat": true, "gitlab-ptt": true, "gitlab-rrt": true,
	"gitlab-deploy-token": true, "gitlab-runner-token": true,
	// Google / Azure.
	"gcp-api-key": true, "gcp-service-account": true, "google-oauth": true,
	"azure-storage-key": true, "azure-ad-client-secret": true,
	"azure-sas-token": true,
	// Chat and email.
	"slack-token": true, "slack-bot-token": true, "slack-user-token": true,
	"slack-app-token": true, "slack-webhook-url": true,
	"discord-bot-token": true, "telegram-bot-token": true,
	"sendgrid-api-token": true, "mailgun-api-key": true,
	"mailchimp-api-key": true, "twilio-api-key": true,
	// Payments and commerce.
	"stripe-access-token": true, "stripe-secret-key": true,
	"square-access-token": true, "shopify-access-token": true,
	"shopify-shared-secret": true, "paypal-oauth": true,
	// Package registries.
	"npm-access-token": true, "pypi-upload-token": true,
	"rubygems-api-token": true, "nuget-api-key": true,
	"dockerhub-pat": true,
	// Platforms.
	"vault-token": true, "vault-batch-token": true, "heroku-api-key": true,
	"digitalocean-pat": true, "digitalocean-access-token": true,
	"openai-api-key": true, "anthropic-api-key": true,
	"huggingface-access-token": true, "databricks-api-token": true,
	"datadog-access-token": true, "new-relic-api-key": true,
	"atlassian-api-token": true, "okta-access-token": true,
	"pulumi-api-token": true, "doppler-api-token": true,
	"grafana-api-key": true, "sentry-access-token": true,
	"postman-api-token": true, "linear-api-key": true,
	"hubspot-api-key": true, "asana-pat": true, "jfrog-api-key": true,
	"snyk-api-token": true, "alibaba-access-key-id": true,
	"twitter-bearer-token": true, "facebook-access-token": true,
	"dropbox-api-token": true,
}

// secretTypeAliases maps a normalised producer name (see secretTypeKey) to its
// canonical secret type: GitHub secret-scanning types and the tool-specific
// rule and category names the bundled parsers emit.
var secretTypeAliases = map[string]string{
	// GitHub secret scanning.
	"github-personal-access-token":              "github-pat",
	"github-oauth-access-token":                 "github-oauth",
	"github-app-installation-access-token":      "github-app-token",
	"github-ssh-private-key":                    "github-ssh-private-key",
	"aws-access-key-id":                         "aws-access-key-id",
	"aws-secret-access-key":                     "aws-secret-access-key",
	"aws-temporary-access-key-id":               "aws-access-key-id",
	"aws-session-token":                         "aws-session-token",
	"google-api-key":                            "gcp-api-key",
	"google-cloud-private-key-id":               "gcp-service-account",
	"google-cloud-service-account-credentials":  "gcp-service-account",
	"google-oauth-client-secret":                "google-oauth",
	"azure-storage-account-key":                 "azure-storage-key",
	"azure-active-directory-application-secret": "azure-ad-client-secret",
	"azure-sas-token":                           "azure-sas-token",
	"slack-api-token":                           "slack-token",
	"slack-incoming-webhook-url":                "slack-webhook-url",
	"slack-workflow-webhook-url":                "slack-webhook-url",
	"stripe-api-key":                            "stripe-secret-key",
	"stripe-live-api-secret-key":                "stripe-secret-key",
	"stripe-test-api-secret-key":                "stripe-secret-key",
	"npm-access-token":                          "npm-access-token",
	"pypi-api-token":                            "pypi-upload-token",
	"sendgrid-api-key":                          "sendgrid-api-token",
	"twilio-account-string-identifier":          "twilio",
	"hashicorp-vault-service-token":             "vault-token",
	"hashicorp-vault-batch-token":               "vault-batch-token",
	"vault-service-token":                       "vault-token",
	"openai-api-key":                            "openai-api-key",
	"anthropic-api-key":                         "anthropic-api-key",
	"shopify-access-token":                      "shopify-access-token",
	"digitalocean-personal-access-token":        "digitalocean-pat",
	"gitlab-access-token":                       "gitlab-pat",
	"gitlab-personal-access-token":              "gitlab-pat",
	"dockerhub-personal-access-token":           "dockerhub-pat",
	"rubygems-api-key":                          "rubygems-api-token",
	"nuget-api-key":                             "nuget-api-key",
	"heroku-platform-api-key":                   "heroku-api-key",
	"discord-bot-token":                         "discord-bot-token",
	"telegram-bot-token":                        "telegram-bot-token",
	// gitleaks and trivy rule ids that differ from the canonical names.
	"github-app":                 "github-app-token",
	"aws-access-key":             "aws-access-key-id",
	"aws-secret-key":             "aws-secret-access-key",
	"aws-secret":                 "aws-secret-access-key",
	"gcp-service-account":        "gcp-service-account",
	"slack-access-token":         "slack-token",
	"slack-legacy-token":         "slack-token",
	"slack-web-hook":             "slack-webhook-url",
	"slack-webhook":              "slack-webhook-url",
	"stripe-secret-token":        "stripe-secret-key",
	"stripe-publishable-token":   "stripe-access-token",
	"pypi-token":                 "pypi-upload-token",
	"npm-token":                  "npm-access-token",
	"jwt-token":                  "jwt",
	"json-web-token":             "jwt",
	"jwt-base64":                 "jwt",
	"rsa-private-key":            "private-key",
	"ssh-private-key":            "private-key",
	"pgp-private-key":            "private-key",
	"private-key-pem":            "private-key",
	"asymmetric-private-key":     "private-key",
	"generic-secret":             "generic-api-key",
	"generic-api-token":          "generic-api-key",
	"api-key":                    "generic-api-key",
	"secret":                     SecretTypeGeneric,
	"token":                      "bearer-token",
	"hardcoded-password":         "password",
	"plaintext-password":         "password",
	"github-token":               "github-pat",
	"gh-pat":                     "github-pat",
	"vault":                      "vault-token",
	"hashicorp-tf-api-token":     "hashicorp",
	"google":                     "gcp",
	"google-cloud":               "gcp",
	"microsoft-azure":            "azure",
	"amazon-web-services":        "aws",
	"amazon":                     "aws",
	"hugging-face":               "huggingface",
	"newrelic":                   "new-relic",
	"digital-ocean":              "digitalocean",
	"docker-hub":                 "docker",
	"dockerhub":                  "docker",
	"uri":                        "basic-auth",
	"url-basic-auth":             "basic-auth",
	"database-connection-string": "connection-string",
}

// secretTypeKey lower-cases s and turns underscores and whitespace into
// single dashes, trimming dashes at either end.
func secretTypeKey(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if r == '_' || r == '-' || unicode.IsSpace(r) {
			dash = b.Len() > 0
			continue
		}
		if dash {
			b.WriteByte('-')
			dash = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// NormalizeSecretType maps a producer's secret type onto the closed
// vocabulary: matched case-insensitively with "_" and whitespace treated as
// "-", known aliases (GitHub secret-scanning types, gitleaks, trivy and SARIF
// rule and category names) mapped to their canonical name, and any other
// non-empty value to "generic". An empty value stays empty. It is idempotent
// on canonical names. A secret type therefore never carries producer text that
// may quote the match.
func NormalizeSecretType(s string) string {
	k := secretTypeKey(s)
	if k == "" {
		return ""
	}
	if c, ok := secretTypeAliases[k]; ok {
		return c
	}
	if secretTypes[k] {
		return k
	}
	return SecretTypeGeneric
}

// IsSecretTypeVocabulary reports whether s is "" or a canonical secret type.
func IsSecretTypeVocabulary(s string) bool {
	return s == "" || secretTypes[s]
}
