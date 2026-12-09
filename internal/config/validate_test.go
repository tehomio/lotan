package config

import (
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

func TestRequireSleepSecondsAcceptsZeroPositiveAndTheMaxBound(t *testing.T) {
	tests := []struct {
		name  string
		value float64
	}{
		{"zero", 0.0},
		{"ordinary positive", 1.5},
		{"exactly MaxSleepSeconds", MaxSleepSeconds},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RequireSleepSeconds(tt.value, "x")
			if err != nil {
				t.Fatalf("RequireSleepSeconds(%v) returned error: %v", tt.value, err)
			}
			if got != tt.value {
				t.Errorf("RequireSleepSeconds(%v) = %v, want %v", tt.value, got, tt.value)
			}
		})
	}
}

func TestRequireSleepSecondsRejects(t *testing.T) {
	tests := []struct {
		name  string
		value float64
	}{
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(1)},
		{"-Inf", math.Inf(-1)},
		{"negative", -1},
		{"over max", MaxSleepSeconds + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RequireSleepSeconds(tt.value, "label")
			if err == nil {
				t.Fatalf("RequireSleepSeconds(%v) = nil error, want a refusal", tt.value)
			}
			if !errors.Is(err, errs.ErrConfig) {
				t.Errorf("RequireSleepSeconds(%v) error does not satisfy errors.Is(err, errs.ErrConfig)", tt.value)
			}
		})
	}
}

// TestRequireComparableSecondsAcceptsZeroPositiveAndNegative proves the
// asymmetry with RequireSleepSeconds that is the whole point of having two
// functions: 0 and -1 both read as "never hold anything back" for a
// comparable-only key, where RequireSleepSeconds would refuse the negative.
// The "far past MaxSleepSeconds" case proves the OTHER half of that
// asymmetry — RequireComparableSeconds has no upper bound at all — so a
// partial swap of the two functions (e.g. accidentally folding
// RequireSleepSeconds's `> MaxSleepSeconds` check into this one) cannot pass
// this table unnoticed.
func TestRequireComparableSecondsAcceptsZeroPositiveAndNegative(t *testing.T) {
	tests := []struct {
		name  string
		value float64
	}{
		{"zero", 0.0},
		{"positive", 5.0},
		{"negative", -1.0},
		{"far past MaxSleepSeconds", MaxSleepSeconds * 1000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RequireComparableSeconds(tt.value, "grace")
			if err != nil {
				t.Fatalf("RequireComparableSeconds(%v) returned error: %v", tt.value, err)
			}
			if got != tt.value {
				t.Errorf("RequireComparableSeconds(%v) = %v, want %v", tt.value, got, tt.value)
			}
		})
	}
}

func TestRequireComparableSecondsRejectsNonFinite(t *testing.T) {
	tests := []struct {
		name  string
		value float64
	}{
		{"NaN", math.NaN()},
		{"+Inf", math.Inf(1)},
		{"-Inf", math.Inf(-1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := RequireComparableSeconds(tt.value, "grace")
			if err == nil {
				t.Fatalf("RequireComparableSeconds(%v) = nil error, want a refusal", tt.value)
			}
			want := "grace must be a finite number of seconds"
			if err.Error() != want {
				t.Errorf("RequireComparableSeconds(%v).Error() = %q, want %q", tt.value, err.Error(), want)
			}
			if !errors.Is(err, errs.ErrConfig) {
				t.Errorf("RequireComparableSeconds(%v) error does not satisfy errors.Is(err, errs.ErrConfig)", tt.value)
			}
		})
	}
}

func TestRequireMemorySizeAccepts(t *testing.T) {
	values := []string{
		"", "0", "8G", "512M", "1.5G", "max", "infinity", "1024", "8g", "512m",
	}
	for _, value := range values {
		t.Run(value, func(t *testing.T) {
			if err := RequireMemorySize(value, "label", "consequence"); err != nil {
				t.Errorf("RequireMemorySize(%q) returned error: %v", value, err)
			}
		})
	}
}

func TestRequireMemorySizeRejects(t *testing.T) {
	values := []string{
		"8GB", "eight", "-1", "8 G", " 8G", "8G\n",
		"１G", // fullwidth digit — [0-9] is not Unicode-aware, unlike \d in some engines
		"٨G", // Arabic-Indic digit — same hole, different script
		"max8", "8Gmax",
		// anchoring probes: an unanchored regexp.MatchString would accept
		// these because the valid shape appears somewhere in the string.
		"junk8Gjunk", "8G junk",
	}
	for _, value := range values {
		t.Run(value, func(t *testing.T) {
			err := RequireMemorySize(value, "worker.limits.memory_high", "some consequence")
			if err == nil {
				t.Fatalf("RequireMemorySize(%q) = nil error, want a refusal", value)
			}
			if !errors.Is(err, errs.ErrConfig) {
				t.Errorf("RequireMemorySize(%q) error does not satisfy errors.Is(err, errs.ErrConfig)", value)
			}
			if !strings.Contains(err.Error(), "worker.limits.memory_high") {
				t.Errorf("error %q does not contain the label", err.Error())
			}
			if !strings.Contains(err.Error(), "some consequence") {
				t.Errorf("error %q does not contain the consequence text", err.Error())
			}
		})
	}
}

func TestIsZeroSize(t *testing.T) {
	tests := []struct {
		value string
		want  bool
	}{
		{"0", true},
		{"00", true},
		{"0.0", true},
		{"0G", true},
		{"0g", true},
		{"0.00T", true},
		{"", false},
		{"8G", false},
		{"max", false},
		{"infinity", false},
		{"0.1", false},
		{"nonsense", false},
	}
	for _, tt := range tests {
		t.Run(tt.value, func(t *testing.T) {
			if got := IsZeroSize(tt.value); got != tt.want {
				t.Errorf("IsZeroSize(%q) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestRequireSliceNameAccepts(t *testing.T) {
	values := []string{"tevel-fleet", "a", "A_b.c-d", "x1"}
	for _, value := range values {
		t.Run(value, func(t *testing.T) {
			if err := RequireSliceName(value, "fleet.slice"); err != nil {
				t.Errorf("RequireSliceName(%q) returned error: %v", value, err)
			}
		})
	}
}

func TestRequireSliceNameRejects(t *testing.T) {
	values := []string{"-Hevil.example.com", ".hidden", "-x", "a b", "a/b", "a:b", ""}
	for _, value := range values {
		t.Run(value, func(t *testing.T) {
			err := RequireSliceName(value, "fleet.slice")
			if err == nil {
				t.Fatalf("RequireSliceName(%q) = nil error, want a refusal", value)
			}
			if !errors.Is(err, errs.ErrConfig) {
				t.Errorf("RequireSliceName(%q) error does not satisfy errors.Is(err, errs.ErrConfig)", value)
			}
			if !strings.Contains(err.Error(), "fleet.slice") {
				t.Errorf("error %q does not contain the label", err.Error())
			}
		})
	}
}

// TestRequireSessionNameAccepts covers both accepting shapes: an empty
// session (the one place RequireSessionName and RequireSliceName differ —
// empty means "whatever session the environment already puts this process
// in", and is never refused) AND an ordinary valid non-empty name. The
// non-empty case matters on its own: without it, a function that rejected
// every non-empty session (not just the leading-dash ones) would still pass
// this file's suite.
func TestRequireSessionNameAccepts(t *testing.T) {
	tests := []struct {
		name    string
		session string
	}{
		{"empty", ""},
		{"valid non-empty name", "tevel-fleet"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RequireSessionName(tt.session, "--session")
			if err != nil {
				t.Fatalf("RequireSessionName(%q) returned error: %v", tt.session, err)
			}
			if got != tt.session {
				t.Errorf("RequireSessionName(%q) = %q, want %q", tt.session, got, tt.session)
			}
		})
	}
}

func TestRequireSessionNameRejectsALeadingDash(t *testing.T) {
	_, err := RequireSessionName("-x", "--session")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Error("RequireSessionName(\"-x\") error does not satisfy errors.Is(err, errs.ErrConfig)")
	}
	if !strings.Contains(err.Error(), "--session") {
		t.Errorf("error %q does not contain the source %q", err.Error(), "--session")
	}
}

func TestRequireUsablePatternsAccepts(t *testing.T) {
	tests := []struct {
		name     string
		patterns []string
	}{
		{"double-star mid-path", []string{".agents/**/*.md"}},
		{"bare double-star", []string{"**"}},
		{"double-star between components", []string{"a/**/b"}},
		{"empty string", []string{""}},
		{"whitespace only", []string{"   "}},
		{"absolute path that does not exist", []string{"/absolute/path/that/does/not/exist"}},
		{"ordinary glob", []string{".shachar/skills/*.md"}},
		{"pattern matching nothing is fine", []string{"nonexistent-dir/*.md"}},
		{"a plain docs glob", []string{"docs/*.md"}},
		{"an actual character class is still fine", []string{"[a-z]*.md"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := RequireUsablePatterns(tt.patterns, "/repo/root", "prompts.worker"); err != nil {
				t.Errorf("RequireUsablePatterns(%v) returned error: %v", tt.patterns, err)
			}
		})
	}
}

func TestRequireUsablePatternsRejects(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
	}{
		{"double-star embedded in a component after a clean leading component", "a/**b"},
		{"double-star embedded, prefix of a component", "**b/c"},
		{"double-star embedded, suffix of a component", "a/b**"},
		// filepath.Match refuses a malformed class, so a pattern that loads can always expand.
		{"unclosed bracket", "a[.md"},
		{"unclosed bracket in a later component", "a/[unclosed"},
		{"a bare bracket", "["},
		{"a trailing backslash", `a\`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			patterns := []string{tt.pattern}
			err := RequireUsablePatterns(patterns, "/repo/root", "prompts.worker")
			if err == nil {
				t.Fatalf("RequireUsablePatterns(%v) = nil error, want a refusal", patterns)
			}
			if !errors.Is(err, errs.ErrConfig) {
				t.Errorf("RequireUsablePatterns(%v) error does not satisfy errors.Is(err, errs.ErrConfig)", patterns)
			}
			if !strings.Contains(err.Error(), "prompts.worker") {
				t.Errorf("error %q does not contain the label", err.Error())
			}
			if !strings.Contains(err.Error(), "is not a usable path or glob") {
				t.Errorf("error %q lacks the refusal wording", err.Error())
			}
			if !strings.Contains(err.Error(), tt.pattern) {
				t.Errorf("error %q does not contain the offending pattern %q", err.Error(), tt.pattern)
			}
		})
	}
}

// TestEveryValidatorErrorSatisfiesConfigAndSchedulerSentinels proves the
// shared property acceptance testing requires of every refusal in this
// file: it is a KindConfig error AND matches the shared ErrScheduler root,
// per errs.Error.Is's contract.
func TestEveryValidatorErrorSatisfiesConfigAndSchedulerSentinels(t *testing.T) {
	_, sleepErr := RequireSleepSeconds(-1, "sleep")
	_, comparableErr := RequireComparableSeconds(math.NaN(), "grace")
	_, sessionErr := RequireSessionName("-x", "--session")

	cases := []struct {
		name string
		err  error
	}{
		{"RequireSleepSeconds", sleepErr},
		{"RequireComparableSeconds", comparableErr},
		{"RequireMemorySize", RequireMemorySize("nonsense", "label", "consequence")},
		{"RequireSliceName", RequireSliceName("", "label")},
		{"RequireSessionName", sessionErr},
		{"RequireUsablePatterns", RequireUsablePatterns([]string{"a**b"}, "/root", "label")},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if tt.err == nil {
				t.Fatal("expected a non-nil error to test")
			}
			if !errors.Is(tt.err, errs.ErrConfig) {
				t.Errorf("%s error does not satisfy errors.Is(err, errs.ErrConfig)", tt.name)
			}
			if !errors.Is(tt.err, errs.ErrScheduler) {
				t.Errorf("%s error does not satisfy errors.Is(err, errs.ErrScheduler)", tt.name)
			}
		})
	}
}
