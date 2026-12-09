package errs

import (
	"errors"
	"io"
	"strings"
	"testing"
)

// construct maps a Kind to the constructor that builds an error of that
// kind, so the matrix test below can drive both axes from the same list.
func construct(k Kind) error {
	switch k {
	case KindScheduler:
		return Schedulerf("scheduler broke")
	case KindConfig:
		return Configf("config broke")
	case KindZellij:
		return Zellijf("zellij broke")
	case KindBeads:
		return Beadsf("beads broke")
	case KindRunNotFound:
		return RunNotFoundf("run not found")
	case KindHerdr:
		return Herdrf("herdr broke")
	case KindHerdrCore:
		return HerdrCoref("hc broke")
	default:
		panic("unhandled kind in test helper")
	}
}

func TestIsMatrix(t *testing.T) {
	kinds := []struct {
		name     string
		kind     Kind
		sentinel error
	}{
		{"Scheduler", KindScheduler, ErrScheduler},
		{"Config", KindConfig, ErrConfig},
		{"Zellij", KindZellij, ErrZellij},
		{"Beads", KindBeads, ErrBeads},
		{"RunNotFound", KindRunNotFound, ErrRunNotFound},
		{"Herdr", KindHerdr, ErrHerdr},
		{"HerdrCore", KindHerdrCore, ErrHerdrCore},
	}

	for _, produced := range kinds {
		for _, target := range kinds {
			produced, target := produced, target
			t.Run(produced.name+"_vs_"+target.name, func(t *testing.T) {
				err := construct(produced.kind)
				got := errors.Is(err, target.sentinel)

				// True exactly on the diagonal (same kind) and throughout
				// the ErrScheduler column (every kind matches the shared
				// root), false everywhere else.
				want := produced.kind == target.kind || target.kind == KindScheduler
				if got != want {
					t.Errorf("errors.Is(%s, %s) = %v, want %v", produced.name, target.name, got, want)
				}
			})
		}
	}
}

func TestWrapSatisfiesConfigSchedulerAndCause(t *testing.T) {
	wrapped := Wrap(KindConfig, io.ErrUnexpectedEOF, "reading %s", "x")

	if !errors.Is(wrapped, ErrConfig) {
		t.Error("expected wrapped error to match ErrConfig")
	}
	if !errors.Is(wrapped, ErrScheduler) {
		t.Error("expected wrapped error to match ErrScheduler")
	}
	if !errors.Is(wrapped, io.ErrUnexpectedEOF) {
		t.Error("expected wrapped error to match its wrapped cause")
	}

	msg := wrapped.Error()
	if !strings.Contains(msg, "reading x") {
		t.Errorf("Error() = %q, want it to contain the formatted text %q", msg, "reading x")
	}
	if !strings.Contains(msg, io.ErrUnexpectedEOF.Error()) {
		t.Errorf("Error() = %q, want it to contain the cause's text %q", msg, io.ErrUnexpectedEOF.Error())
	}
}

func TestForeignErrorNeverMatchesScheduler(t *testing.T) {
	plain := errors.New("plain")
	if errors.Is(plain, ErrScheduler) {
		t.Error("a foreign error must never be mistaken for a deliberate one")
	}
}

// TestDeliberateErrorNeverMatchesForeignTarget covers the reverse direction
// from TestForeignErrorNeverMatchesScheduler: a deliberate *Error — unwrapped
// or wrapping a cause — must never report a match against a target that
// isn't one of our own sentinels. This pins the type-assertion guard at the
// top of Is on both the plain and the wrapped path.
func TestDeliberateErrorNeverMatchesForeignTarget(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{"unwrapped", Configf("x")},
		{"wrapped", Wrap(KindConfig, io.ErrUnexpectedEOF, "reading %s", "x")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if errors.Is(tt.err, io.EOF) {
				t.Errorf("errors.Is(%v, io.EOF) = true, want false: a deliberate error must never match an unrelated foreign target", tt.err)
			}
		})
	}
}

func TestErrorWithNoCauseIsExactlyFormattedString(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"Configf", Configf("bad key %q", "port"), `bad key "port"`},
		{"Zellijf", Zellijf("not in zellij"), "not in zellij"},
		{"Beadsf", Beadsf("bd exit %d", 1), "bd exit 1"},
		{"RunNotFoundf", RunNotFoundf("run %s missing", "abc"), "run abc missing"},
		{"Schedulerf", Schedulerf("generic %s", "failure"), "generic failure"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.err.Error(); got != tt.want {
				t.Errorf("Error() = %q, want %q", got, tt.want)
			}
		})
	}
}
