package term

import "testing"

func TestFirstAndLastLineCutAtEveryLineBreak(t *testing.T) {
	for _, sep := range []string{"\n", "\r\n", "\r", "\v", "\f", "\x1c", "\x1d", "\x1e", "\u0085", "\u2028", "\u2029"} {
		text := "first" + sep + "middle" + sep + "last"
		if got := FirstLine(text); got != "first" {
			t.Errorf("FirstLine(%q) = %q, want %q", text, got, "first")
		}
		if got := LastLine(text); got != "last" {
			t.Errorf("LastLine(%q) = %q, want %q", text, got, "last")
		}
	}
}

func TestFirstAndLastLineKeepTextWithoutABreak(t *testing.T) {
	for _, text := range []string{"", "one line", "tab\tand\x1bescape", "\x1f unit separator is not a break"} {
		if got := FirstLine(text); got != text {
			t.Errorf("FirstLine(%q) = %q, want it unchanged", text, got)
		}
		if got := LastLine(text); got != text {
			t.Errorf("LastLine(%q) = %q, want it unchanged", text, got)
		}
	}
}

func TestLastLineOfATrailingBreakIsEmpty(t *testing.T) {
	if got := LastLine("text\u2028"); got != "" {
		t.Errorf("LastLine = %q, want empty", got)
	}
}
