package main

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/worker"
)

// The four refusal reasons validateRunID can give, verbatim substrings of
// its distinct error messages. A reject row names exactly one of these as
// wantSubstring; the test asserts that reason is present AND that the other
// three are ABSENT, so a single merged message that happens to mention every
// reason (collapsing the four refusals into one) cannot pass every row.
const (
	// reasonEmpty is a slice of the sentence errRunIDEmpty carries, the reply
	// to `report --phase x`, `done`, `release`, `archive`, `brief hello`,
	// `ask --question q --no-wait` and their siblings with
	// $TEVEL_SCHEDULER_RUN unset.
	reasonEmpty       = "no run id: pass --run <bead-id>"
	reasonSlash       = "single path component"
	reasonDotRelative = "relative to the runs directory"
	reasonReserved    = "reserved for the scheduler"
)

var allRefusalReasons = []string{reasonEmpty, reasonSlash, reasonDotRelative, reasonReserved}

func TestResolveExternalAndSchedulerCapableRuns(t *testing.T) {
	tests := []struct {
		name          string
		resolve       func(string) (string, error)
		raw           string
		env           string
		want          string
		wantSubstring string
	}{
		{"external keeps nonempty raw", resolveExternalRun, "raw-run", "env-run", "raw-run", ""},
		{"external falls back to worker env", resolveExternalRun, "", "env-run", "env-run", ""},
		{"external rejects empty fallback", resolveExternalRun, "", "", "", reasonEmpty},
		{"external refuses scheduler run", resolveExternalRun, config.SchedulerRunID, "env-run", "", reasonReserved},
		{"external rejects escaped fallback", resolveExternalRun, "", "../escape", "", reasonSlash},
		{"scheduler capable keeps nonempty raw", resolveSchedulerCapableRun, "raw-run", "env-run", "raw-run", ""},
		{"scheduler capable falls back to worker env", resolveSchedulerCapableRun, "", "env-run", "env-run", ""},
		{"scheduler capable rejects empty fallback", resolveSchedulerCapableRun, "", "", "", reasonEmpty},
		{"scheduler capable accepts scheduler run", resolveSchedulerCapableRun, config.SchedulerRunID, "env-run", config.SchedulerRunID, ""},
		{"scheduler capable rejects escaped fallback", resolveSchedulerCapableRun, "", "/etc", "", reasonSlash},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(worker.EnvRun, tc.env)
			got, err := tc.resolve(tc.raw)
			if tc.wantSubstring != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantSubstring) {
					t.Fatalf("resolve(%q) = (%q, %v), want error containing %q", tc.raw, got, err, tc.wantSubstring)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("resolve(%q) = (%q, %v), want (%q, nil)", tc.raw, got, err, tc.want)
			}
		})
	}
}

func TestResolveAnswerRunUsesSchedulerWithoutWorkerEnv(t *testing.T) {
	t.Setenv(worker.EnvRun, "worker-run")
	got, err := resolveAnswerRun("")
	if err != nil || got != config.SchedulerRunID {
		t.Fatalf("resolveAnswerRun(empty) = (%q, %v), want (%q, nil)", got, err, config.SchedulerRunID)
	}

	got, err = resolveAnswerRun("raw-run")
	if err != nil || got != "raw-run" {
		t.Fatalf("resolveAnswerRun(raw) = (%q, %v), want (raw-run, nil)", got, err)
	}

	if _, err := resolveAnswerRun("../escape"); err == nil || !strings.Contains(err.Error(), reasonSlash) {
		t.Fatalf("resolveAnswerRun(path escape) error = %v, want %q", err, reasonSlash)
	}
}

// TestValidateRunIDRefusesAnythingThatCanLeaveTheStateDir pins the refusal
// acceptance criterion 2 names — a leading "/" and any ".." segment — via the
// broader single-path-component rule that subsumes it, plus the "" / "." /
// ".." collapse cases and the config.SchedulerRunID reservation. Each reject
// row also asserts the other three refusal reasons are absent from the
// error, so the four reasons can't be told apart by a single catch-all
// message that happens to mention all of them.
//
// The accept rows pin the deliberate non-goals alongside the refusals:
// validateRunID is not a bead-id validator (shape is left unchecked, so a
// dotfile-shaped id and one containing ".." as a substring rather than a
// whole segment are both fine, and non-ASCII ids are fine too), and
// config.SchedulerRunID is refused only from a caller passing externalRun —
// it is not refused outright.
//
// The "scheduler scope" reject rows exist because scope only gates the LAST
// branch: a refactor that early-returns nil whenever scope == schedulerRun —
// the plausible mutant for a parameter whose whole purpose is "permit more"
// — would leave every other row in this table green while
// `answer --run /etc` (or any path-escape value passed with schedulerRun,
// since `answer` is one of the two bind points THE runIDScope PARAMETER in
// runid.go names) became writable. These rows prove the path-escape checks
// apply under BOTH scopes, not just externalRun.
func TestValidateRunIDRefusesAnythingThatCanLeaveTheStateDir(t *testing.T) {
	cases := []struct {
		name          string
		runID         string
		scope         runIDScope
		wantSubstring string // empty means "must be accepted"
	}{
		{"empty", "", externalRun, reasonEmpty},
		{"bare root", "/", externalRun, reasonSlash},
		{"leading slash", "/etc", externalRun, reasonSlash},
		{"absolute journal target", "/etc/passwd", externalRun, reasonSlash},
		{"leading dot-dot", "../x", externalRun, reasonSlash},
		{"interior dot-dot", "a/../b", externalRun, reasonSlash},
		{"trailing dot-dot", "a/..", externalRun, reasonSlash},
		{"bare dot-dot", "..", externalRun, reasonDotRelative},
		{"bare dot", ".", externalRun, reasonDotRelative},
		{"ordinary id with separator", "tevel-a/b", externalRun, reasonSlash},
		{"scheduler run from outside", config.SchedulerRunID, externalRun, reasonReserved},
		{"absolute rel, scheduler scope", "/etc", schedulerRun, reasonSlash},
		{"bare dot-dot, scheduler scope", "..", schedulerRun, reasonDotRelative},

		{"an ordinary run id", "tevel-m9zu6.17", externalRun, ""},
		{"an ordinary run id, scheduler allowed", "tevel-m9zu6.17", schedulerRun, ""},
		{"the scheduler's own run, allowed", config.SchedulerRunID, schedulerRun, ""},
		{"only the exact constant is reserved", config.SchedulerRunID + "2", externalRun, ""},
		{"shape is deliberately not validated: internal space", "a b", externalRun, ""},
		{"shape is deliberately not validated: leading dash", "-x", externalRun, ""},
		{"a dotfile-shaped id is not a dot-relative id", ".hidden", externalRun, ""},
		{"a run of dots inside an id is not the dot-relative id", "a..b", externalRun, ""},
		// U+4E2D U+6587 ("Chinese") + "run", written as escapes rather than
		// a pasted glyph so the exact codepoints are visible to Read.
		{"non-ASCII ids are accepted", "\u4e2d\u6587run", externalRun, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateRunID(tc.runID, tc.scope)
			if tc.wantSubstring == "" {
				if err != nil {
					t.Fatalf("validateRunID(%q, %v) = %v, want nil",
						tc.runID, tc.scope, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateRunID(%q, %v) = nil, want error containing %q",
					tc.runID, tc.scope, tc.wantSubstring)
			}
			if !strings.Contains(err.Error(), tc.wantSubstring) {
				t.Fatalf("validateRunID(%q, %v) = %q, want it to contain %q",
					tc.runID, tc.scope, err.Error(), tc.wantSubstring)
			}
			for _, other := range allRefusalReasons {
				if other == tc.wantSubstring {
					continue
				}
				// Every refusal message embeds %q of the run id, so a future
				// reject row whose run id itself contains one of the OTHER
				// three reason substrings (e.g. a run id containing the text
				// "reserved for the scheduler") would fail this assertion for
				// a reason unrelated to which refusal actually fired. No
				// current row's runID does; keep it that way when adding one.
				if strings.Contains(err.Error(), other) {
					t.Fatalf("validateRunID(%q, %v) = %q, want it NOT to also contain %q "+
						"(the refusal reasons must stay distinguishable)",
						tc.runID, tc.scope, err.Error(), other)
				}
			}
		})
	}
}
