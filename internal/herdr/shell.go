package herdr

import (
	"strings"

	"github.com/tehomio/lotan/internal/term"
)

// shellQuote renders argv as ONE line of shell input: every element is
// single-quoted, and the elements are joined by single spaces. An empty argv
// is "".
//
// Inside an element a single quote becomes the four bytes quote,
// backslash, quote, quote (close, escaped quote, reopen) and a backslash
// becomes quote, backslash, backslash, quote (close, escaped backslash,
// reopen); the Go literals in shellQuote's body spell both out.
// The second rule is for fish: fish treats \\ and \' as escapes INSIDE single
// quotes where POSIX sh does not, so a backslash left inside a quoted span
// would be read differently by the two. With both rules no backslash ever
// sits between an opening and a closing quote, and sh and fish parse the
// line identically.
//
// The walk is byte-wise: both special characters are ASCII, so every other
// byte, including invalid UTF-8, is copied through unchanged.
//
// It is a pure function. A newline is quoted like any other byte; refusing
// control bytes is multiplexer.LaunchSafe's job, which NewPane runs first.
func shellQuote(argv []string) string {
	words := make([]string, 0, len(argv))
	for _, arg := range argv {
		var b strings.Builder
		b.WriteByte('\'')
		for i := 0; i < len(arg); i++ {
			switch c := arg[i]; c {
			case '\'':
				b.WriteString(`'\''`)
			case '\\':
				b.WriteString(`'\\'`)
			default:
				b.WriteByte(c)
			}
		}
		b.WriteByte('\'')
		words = append(words, b.String())
	}
	return strings.Join(words, " ")
}

// writeLine renders the wire form of a typed line: collapsed, scrubbed,
// collapsed again. It returns "" when the text has no content to send, which
// is the signal not to call herdr at all.
//
// It is a COPY of internal/zellij's writeLine, not an import: that one is
// unexported. Read its doc comment in zellij.go for why the order is
// load-bearing (collapsing first keeps a deleted control character from
// fusing words a real separator split; the second collapse closes the gap a
// field that scrubs to nothing leaves behind). The two copies must stay the
// same three steps.
func writeLine(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	scrubbed := term.ScrubName(collapsed)
	return strings.Join(strings.Fields(scrubbed), " ")
}
