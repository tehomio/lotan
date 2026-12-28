// This file renders a Report; the package documentation is in drainstatus.go.

package drainstatus

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"

	"github.com/tehomio/lotan/internal/term"
)

// Text renders the report in its fixed human format.
func (r Report) Text() string {
	if len(r.Entries) == 0 {
		return "no drain is active\n" + r.DeployAuth.Line()
	}
	var b strings.Builder
	fmt.Fprintf(&b, "mode: %s, %d drain(s)\n", r.Mode, len(r.Entries))
	for _, e := range r.Entries {
		ceiling := "none"
		if e.MaxPriority != nil {
			ceiling = fmt.Sprintf("P%d", *e.MaxPriority)
		}
		fmt.Fprintf(&b, "drain %d. %s [%s] P%d ceiling %s — %s\n", e.Rank, e.ID, e.Kind, e.Priority, ceiling, e.Title)
		fmt.Fprintf(&b, "  %d/%d closed, %d workable", e.Closed, e.Total, e.Workable)
		if e.Done {
			b.WriteString(", done")
		}
		b.WriteString("\n")
		if len(e.WaitingOn) > 0 {
			parts := make([]string, len(e.WaitingOn))
			for i, w := range e.WaitingOn {
				parts[i] = w.Waiting()
			}
			fmt.Fprintf(&b, "  waiting on: %s\n", strings.Join(parts, ", "))
		}
		if e.Closeout != nil {
			b.WriteString("  " + e.Closeout.Line() + "\n")
		}
		for _, line := range []struct {
			label string
			ids   []string
		}{
			{"blocked", e.Blocked},
			{"needs-human", e.NeedsHuman},
			{"no-auto", e.NoAuto},
			{"post-merge", e.PostMerge},
			{"pulled in above ceiling", e.PulledIn},
		} {
			if len(line.ids) > 0 {
				fmt.Fprintf(&b, "  %s: %s\n", line.label, strings.Join(line.ids, ", "))
			}
		}
		if len(e.Outside) > 0 {
			parts := make([]string, len(e.Outside))
			for i, o := range e.Outside {
				parts[i] = fmt.Sprintf("%s (%s, P%d)", o.ID, o.Status, o.Priority)
			}
			fmt.Fprintf(&b, "  blocked from outside: %s\n", strings.Join(parts, ", "))
		}
		if e.WedgedReason != "" {
			fmt.Fprintf(&b, "  wedged: %s\n", e.WedgedReason)
		} else if e.Wedged {
			b.WriteString("  wedged: yes\n")
		}
		if e.Note != "" {
			fmt.Fprintf(&b, "  note: %s\n", e.Note)
		}
	}
	b.WriteString(FleetIdleLine(r.IdleWaitingFor))
	b.WriteString(r.DeployAuth.Line())
	return b.String()
}

// FleetIdleLine renders the fleet-idle waiting summary line with a trailing
// newline, or "" when reasons has no non-empty entries. Each reason is folded
// onto one line and control-scrubbed so multi-line or escape-bearing text
// cannot forge extra lines or terminal controls.
func FleetIdleLine(reasons []string) string {
	var clean []string
	for _, r := range reasons {
		if s := foldIdleReason(r); s != "" {
			clean = append(clean, s)
		}
	}
	if len(clean) == 0 {
		return ""
	}
	return "the fleet is idle, it waits for: " + strings.Join(clean, "; ") + "\n"
}

// foldIdleReason collapses line breaks and other whitespace into single spaces
// and strips terminal/bidi control characters so an idle reason stays on one
// scrubbed line.
func foldIdleReason(text string) string {
	collapsed := strings.Join(strings.FieldsFunc(text, isIdleReasonBreak), " ")
	scrubbed := term.ScrubName(collapsed)
	return strings.Join(strings.FieldsFunc(scrubbed, isIdleReasonBreak), " ")
}

func isIdleReasonBreak(r rune) bool {
	return unicode.IsSpace(r) || term.IsLineBreak(r)
}

// Line renders the deploy authorization as one `deploy-auth: ...` line with a
// trailing newline: its expiry (or no expiry) and note, or BLOCKED BY DEPLOY
// HOLD when a hold stops an active grant. A nil receiver renders "".
func (d *DeployAuth) Line() string {
	if d == nil {
		return ""
	}
	return LineFor(d.Active, d.DeployHold, d.HoldReason, d.GrantID, d.ExpiresAt, d.NoExpiry, d.Note) + "\n"
}

// LineFor is the one deploy-auth summary line, without a newline, shared by
// every surface (standalone and hub status). A hold with no active grant
// still reads as held.
func LineFor(active, hold bool, holdReason, grantID, expiresAt string, noExpiry bool, note string) string {
	var b strings.Builder
	b.WriteString("deploy-auth: ")
	switch {
	case hold:
		b.WriteString("BLOCKED BY DEPLOY HOLD")
		if holdReason != "" {
			b.WriteString(" (" + holdReason + ")")
		}
		if !active {
			return b.String()
		}
		b.WriteString("; grant active, ")
	case active:
		b.WriteString("active, ")
	default:
		return b.String() + "none"
	}
	if noExpiry {
		b.WriteString("no expiry")
	} else {
		b.WriteString("expires " + expiresAt)
	}
	if grantID != "" {
		b.WriteString(" [" + grantID + "]")
	}
	if note != "" {
		b.WriteString(" — " + note)
	}
	return b.String()
}

// Waiting renders a blocker the drain waits on as `id "Title" (status, Pn)`, or
// `id (status, Pn)` when it has no title.
func (b Blocker) Waiting() string {
	ref := b.ID
	if b.Title != "" {
		ref += fmt.Sprintf(" %q", b.Title)
	}
	return fmt.Sprintf("%s (%s, P%d)", ref, b.Status, b.Priority)
}

// Line renders the closeout as one `closeout: <stage> ...` line: the stage,
// then whichever PR, release PR, release run, tag and detail it has.
func (c Closeout) Line() string {
	parts := []string{c.Stage}
	if c.PRURL != "" || c.PRNumber > 0 {
		parts = append(parts, closeoutRef("PR", c.PRNumber, c.PRURL))
	}
	if c.ReleasePRURL != "" || c.ReleasePRNumber > 0 {
		parts = append(parts, closeoutRef("release PR", c.ReleasePRNumber, c.ReleasePRURL))
	}
	if c.ReleaseRunURL != "" {
		parts = append(parts, "release run "+c.ReleaseRunURL)
	}
	if c.ReleaseTag != "" {
		parts = append(parts, "tag "+c.ReleaseTag)
	}
	line := "closeout: " + parts[0]
	if len(parts) > 1 {
		line += " (" + strings.Join(parts[1:], ", ") + ")"
	}
	if c.Detail != "" {
		line += " — " + c.Detail
	}
	return line
}

func closeoutRef(label string, number int, url string) string {
	ref := label
	if number > 0 {
		ref += fmt.Sprintf(" #%d", number)
	}
	if url != "" {
		ref += " " + url
	}
	return ref
}

// JSON renders the report as indented JSON with a trailing newline. A nil
// entry list or slice renders as [], never null, so a hand-built Report carries
// the same document Measure produces.
func (r Report) JSON() ([]byte, error) {
	entries := make([]Entry, len(r.Entries))
	for i, e := range r.Entries {
		e.Blocked = nonNil(e.Blocked)
		e.NeedsHuman = nonNil(e.NeedsHuman)
		e.NoAuto = nonNil(e.NoAuto)
		e.PulledIn = nonNil(e.PulledIn)
		if e.Outside == nil {
			e.Outside = []Blocker{}
		}
		entries[i] = e
	}
	r.Entries = entries
	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
