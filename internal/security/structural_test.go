package security

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"
)

// Zero-echo fixture values: an AWS-style base64 secret key, a password that
// punctuation splits into short runs, and a raw secret_type quoting a value.
const (
	zeAWS  = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	zePW   = "Xk9!mQ2$vL7#pR4@zW"
	zeRAWT = "hunter2-Xk9!mQ2$vL7#pR4@zW"
)

// assertNoPart fails when any 6-byte substring of a fixture value appears.
func assertNoPart(t *testing.T, what, out string, values ...string) {
	t.Helper()
	for _, v := range values {
		for i := 0; i+6 <= len(v); i++ {
			if strings.Contains(out, v[i:i+6]) {
				t.Fatalf("%s echoes part %q of a fixture value: %.200q", what, v[i:i+6], out)
			}
		}
	}
}

func genericBatch(t *testing.T, findings ...map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"schema": SchemaFinding, "repo": "o/r", "findings": findings})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// zeroEchoLeak is a secret_leak with no location whose structural fields all
// carry fixture values.
func zeroEchoLeak(externalID string) map[string]any {
	return map[string]any{
		"kind": "secret_leak", "severity": "critical", "title": "leak " + zePW, "source": "ci",
		"external_id": externalID, "advisory_id": zePW, "aliases": []string{zePW},
		"package_name": zePW, "ecosystem": zePW, "installed_version": zePW, "fixed_version": zePW,
		"secret_type": zeRAWT, "rule_id": zePW,
	}
}

func TestParseSecretScanningAlertsKeepDistinctIdentities(t *testing.T) {
	alert := func(id string) map[string]any {
		return map[string]any{"kind": "secret_leak", "severity": "critical", "title": "Leaked GitHub PAT",
			"source": "github-secret-scanning", "external_id": id, "secret_type": "github_personal_access_token"}
	}
	got, err := Parse(SourceGeneric, genericBatch(t, alert("secret-scanning:1"), alert("secret-scanning:2")), ParseOptions{})
	if err != nil || len(got) != 2 {
		t.Fatalf("Parse = %+v, %v", got, err)
	}
	for i, f := range got {
		if f.ExternalID != "secret-scanning:"+string(rune('1'+i)) || f.SecretType != "github-pat" {
			t.Fatalf("alert %d = %+v", i, f)
		}
	}
	if got[0].Fingerprint == got[1].Fingerprint {
		t.Fatal("two alerts collapsed into one identity")
	}
}

// structuralFields places v in one structural field of a non-leak finding.
var structuralFields = map[string]func(f map[string]any, v string){
	"external_id":       func(f map[string]any, v string) { f["external_id"] = v },
	"advisory_id":       func(f map[string]any, v string) { f["advisory_id"] = v },
	"aliases":           func(f map[string]any, v string) { f["aliases"] = []string{"CVE-2024-1234", v} },
	"package_name":      func(f map[string]any, v string) { f["package_name"] = v },
	"ecosystem":         func(f map[string]any, v string) { f["ecosystem"] = v },
	"installed_version": func(f map[string]any, v string) { f["installed_version"] = v },
	"fixed_version":     func(f map[string]any, v string) { f["fixed_version"] = v },
	"rule_id":           func(f map[string]any, v string) { f["rule_id"] = v },
}

func nonLeak(kind string) map[string]any {
	f := map[string]any{"kind": kind, "severity": "high", "title": "Weak query", "source": "ci"}
	if kind == "cve" {
		f["advisory_id"], f["package_name"] = "CVE-2024-1234", "example.com/lib"
	} else {
		// A known static-analysis tool, so a rule naming a credential without
		// exposing one (js/insufficient-password-hash) stays sast.
		f["rule_id"], f["detail"] = "G201", map[string]string{"tool": "semgrep"}
	}
	return f
}

// TestParseZeroEchoesStructuralFields: a secret_leak keeps only coordinates
// and identity, and any other kind refuses a secret-shaped structural value.
func TestParseZeroEchoesStructuralFields(t *testing.T) {
	t.Run("leak keeps only coordinates and identity", func(t *testing.T) {
		got, err := Parse(SourceGeneric, genericBatch(t, zeroEchoLeak(zeAWS)), ParseOptions{})
		if err != nil || len(got) != 1 {
			t.Fatalf("Parse = %+v, %v", got, err)
		}
		f := got[0]
		assertNoPart(t, "leak", marshal(t, f), zeAWS, zePW, zeRAWT)
		if f.SecretType != "generic" || f.RuleID != "" || f.Title != "Secret detected: generic" ||
			!regexp.MustCompile(`^leak-[0-9a-f]{16}$`).MatchString(f.ExternalID) || !fingerprintRE.MatchString(f.Fingerprint) {
			t.Fatalf("leak = %+v", f)
		}
		again := ScrubFinding(f)
		again.Fingerprint = Fingerprint(again)
		if marshal(t, again) != marshal(t, f) {
			t.Fatalf("re-scrub changed the leak:\n%s\n%s", marshal(t, again), marshal(t, f))
		}

		// Location-less leaks keep one identity per external id.
		other, err := Parse(SourceGeneric, genericBatch(t, zeroEchoLeak(zeAWS+"x")), ParseOptions{})
		if err != nil || other[0].Fingerprint == f.Fingerprint {
			t.Fatalf("distinct external ids share fingerprint %s (%v)", f.Fingerprint, err)
		}
		same, err := Parse(SourceGeneric, genericBatch(t, zeroEchoLeak(zeAWS)), ParseOptions{})
		if err != nil || same[0].Fingerprint != f.Fingerprint {
			t.Fatalf("same input fingerprints differ (%v)", err)
		}
	})
	for _, kind := range []string{"sast", "cve"} {
		t.Run(kind+" refuses secret-shaped values", func(t *testing.T) {
			for field, set := range structuralFields {
				for _, v := range []string{zeAWS, zePW} {
					f := nonLeak(kind)
					set(f, v)
					got, err := Parse(SourceGeneric, genericBatch(t, f), ParseOptions{})
					if !errors.Is(err, ErrRawSecret) || !strings.Contains(err.Error(), "in "+field) {
						t.Fatalf("%s: Parse = %+v, %v; want ErrRawSecret in %s", field, got, err, field)
					}
					assertNoPart(t, kind+" "+field+" error", err.Error(), v)
				}
			}
		})
	}
}

func TestParseAcceptsRealStructuralValuesVerbatim(t *testing.T) {
	accept := map[string][]string{
		"advisory_id": {"CVE-2024-1234567", "GHSA-8r8j-xvfj-36f9", "GO-2024-2687", "PYSEC-2023-117", "RUSTSEC-2023-0071",
			"SNYK-JS-JSONWEBTOKEN-3180022", "openSUSE-SU-2023:4567-1", "TEMP-0290435-0B57B5", "DLA-3436-1"},
		"installed_version": {"2.36.1-8+deb11u1", "1.1.1n-0+deb11u3", "7.81.0-1ubuntu1.10", "1.2.3-1.el8_9.x86_64",
			"1:2.36.1-8+deb11u1", "v0.0.0-20230101120000-abcdef123456", "1.0.0-rc.1+build.5"},
		"package_name": {"github.com/aws/aws-sdk-go-v2/service/ec2instanceconnect", "github.com/Masterminds/semver/v3",
			"org.apache.logging.log4j:log4j-core", "@angular/core", "jwt-go", "secretstorage"},
		"rule_id": {"python.lang.security.insecure-hash-algorithms-md5", "js/insufficient-password-hash",
			"python.django.security.audit.unvalidated-password.unvalidated-password", "AVD-AWS-0086", "CKV_AWS_21", "java:S2068"},
		"external_id": {"dependabot:42", "code-scanning:7"},
	}
	accept["aliases"] = accept["advisory_id"]
	accept["fixed_version"] = accept["installed_version"]
	for field, values := range accept {
		kinds := []string{"cve", "sast"}
		if field == "rule_id" {
			kinds = []string{"sast"}
		}
		for _, kind := range kinds {
			for _, v := range values {
				f := nonLeak(kind)
				structuralFields[field](f, v)
				got, err := Parse(SourceGeneric, genericBatch(t, f), ParseOptions{})
				if err != nil || len(got) != 1 {
					t.Fatalf("%s %s %q: Parse = %+v, %v", kind, field, v, got, err)
				}
				var kept map[string]any
				if err := json.Unmarshal([]byte(marshal(t, got[0])), &kept); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(marshal(t, kept[field]), marshal(t, v)) || got[0].Kind != Kind(kind) {
					t.Fatalf("%s %s %q not kept verbatim: %+v", kind, field, v, got[0])
				}
			}
		}
	}
}
