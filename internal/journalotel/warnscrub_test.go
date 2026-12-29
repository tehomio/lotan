package journalotel_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// warnBodies runs both warn entry points over s and returns the exported bodies.
func warnBodies(t *testing.T, s string) []string {
	t.Helper()
	rec := telemetrytest.Install(t)
	journalotel.LogTickErrors(context.Background(), rec.Providers, "shachar", []string{s})
	journalotel.LogNotify(context.Background(), rec.Providers, "d", s)
	recs := rec.Logs.Records()
	if len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}
	return []string{recs[0].Body().AsString(), recs[1].Body().AsString()}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Telemetry redaction (R11)
func TestWarnBodyRedactsURLUserinfo(t *testing.T) {
	in := "git fetch failed: https://bob:s3cr3t-token@github.com/x/y.git: denied; also ssh://tok@host/r"
	for i, b := range warnBodies(t, in) {
		if strings.Contains(b, "s3cr3t") || strings.Contains(b, "bob") || strings.Contains(b, "tok@") {
			t.Errorf("path %d leaked userinfo: %q", i, b)
		}
		if !strings.Contains(b, "https://[REDACTED]@github.com/x/y.git") || !strings.Contains(b, "denied") {
			t.Errorf("path %d over-redacted: %q", i, b)
		}
	}
}

func TestWarnBodyRedactsUserinfoSplitByAControlCharacter(t *testing.T) {
	// The \n and \t stop the userinfo pattern; stripping them afterwards would rejoin the credential.
	in := "fetch https://bob\n:s3cr3t@github.com/x and https://al\tice:pw2@h/y"
	for i, b := range warnBodies(t, in) {
		if strings.Contains(b, "s3cr3t") || strings.Contains(b, "pw2") || strings.Contains(b, "bob") {
			t.Errorf("path %d leaked userinfo rejoined by control stripping: %q", i, b)
		}
	}
}

func TestWarnBodyStripsControlCharacters(t *testing.T) {
	in := "a\x00b\x1b[31mc\nd\re\tf\x7fg\u0085h"
	for i, b := range warnBodies(t, in) {
		if b != "ab[31mcdefgh" {
			t.Errorf("path %d = %q", i, b)
		}
	}
}

func TestWarnBodyIsCappedAt512Runes(t *testing.T) {
	// multi-byte runes: a byte cap would split one; a missing cap would keep all 1000.
	in := strings.Repeat("é", 1000)
	for i, b := range warnBodies(t, in) {
		if want := strings.Repeat("é", 512); b != want {
			t.Errorf("path %d: len %d runes, want 512 intact", i, len([]rune(b)))
		}
	}
	short := strings.Repeat("x", 512)
	for i, b := range warnBodies(t, short) {
		if b != short {
			t.Errorf("path %d truncated a body at the cap", i)
		}
	}
}

func TestWarnBodyRedactsBeforeCapping(t *testing.T) {
	// The credential straddles the cap: only its leading part would survive a cap-first
	// scrub, and with the '@' cut off the pattern could no longer find it.
	in := strings.Repeat("x", 495) + " https://user:hunter2hunter2@h/p"
	for i, b := range warnBodies(t, in) {
		if strings.Contains(b, "hunter2") || strings.Contains(b, "user:") {
			t.Errorf("path %d leaked credential across the cap: %q", i, b[480:])
		}
	}
}
