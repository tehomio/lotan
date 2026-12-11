package notify

import (
	"context"
	"strings"
	"unicode"
)

const (
	maxDesktopTitle = 120
	maxDesktopBody  = 400
)

// macScript reads title and body from argv, so event text is never spliced
// into AppleScript source.
var macScript = []string{
	"on run argv",
	"display notification (item 2 of argv) with title (item 1 of argv)",
	"end run",
}

func (d *Dispatcher) desktop(ctx context.Context, event Event) error {
	// The "shachar: " prefix keeps the title from ever reading as an option.
	title := "shachar: " + clean(event.Title, maxDesktopTitle)
	body := clean(event.Summary, maxDesktopBody)
	if body == "" {
		body = clean(event.Kind, maxDesktopTitle)
	}
	switch d.goos {
	case "darwin":
		argv := []string{"osascript"}
		for _, line := range macScript {
			argv = append(argv, "-e", line)
		}
		return d.run(ctx, append(argv, title, body), nil)
	case "linux":
		return d.run(ctx, []string{"notify-send", "--app-name=shachar", "--", title, body}, nil)
	}
	return deliveryError("unsupported platform")
}

// clean flattens control characters to spaces and truncates to limit runes.
func clean(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > limit {
		s = string(r[:limit-1]) + "…"
	}
	return s
}
